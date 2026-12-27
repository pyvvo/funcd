package aesgcm

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/store"
)

// Keys are a server's Secrets keys (ADR-0380 Decision 1). Current seals. While the operator replaces it, Previous, or
// plaintext with PreviousNone, still opens.
type Keys struct {
	Current, Previous []byte
	PreviousNone      bool
}

// Replacing reports whether stored values may still need another key than Current.
func (k Keys) Replacing() bool { return k.Previous != nil || k.PreviousNone }

// Check refuses keys that describe no change, or that are no AES-256 key, as fault.Invalid.
func (k Keys) Check(op string) error {
	switch {
	case k.Current == nil && k.Replacing():
		return fault.Invalidf(op, "a previous Secrets key goes with a current one")
	case k.Previous != nil && k.PreviousNone:
		return fault.Invalidf(op, "the server had a previous Secrets key or none, not both")
	case k.Previous != nil && bytes.Equal(k.Previous, k.Current):
		return fault.Invalidf(op, "the previous Secrets key is the current one")
	}
	for _, key := range [][]byte{k.Current, k.Previous} {
		if key == nil {
			continue
		}
		if _, err := newGCM(op, key); err != nil {
			return err
		}
	}
	return nil
}

type keyring struct {
	current, previous store.Encryptor
	plain             bool
}

// NewKeyring is the store.Resealer of k: it seals under Current, and opens what Current, Previous or, with
// PreviousNone, no key left. A sealed value names no key, so it tries both: AES-GCM opens under the right one only.
func NewKeyring(k Keys) (store.Resealer, error) {
	const op = "secrets.aesgcm.NewKeyring"
	if err := k.Check(op); err != nil {
		return nil, err
	}
	current, err := NewAESEncryptor(k.Current)
	if err != nil {
		return nil, err
	}
	r := &keyring{current: current, plain: k.PreviousNone}
	if k.Previous != nil {
		if r.previous, err = NewAESEncryptor(k.Previous); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *keyring) Encrypt(ctx context.Context, plaintext []byte) ([]byte, error) {
	return r.current.Encrypt(ctx, plaintext)
}

func (r *keyring) Decrypt(ctx context.Context, data []byte) ([]byte, error) {
	plaintext, _, err := r.open(ctx, data)
	return plaintext, err
}

func (r *keyring) Reseal(ctx context.Context, data []byte) ([]byte, bool, error) {
	plaintext, stale, err := r.open(ctx, data)
	if err != nil || !stale {
		return data, false, err
	}
	sealed, err := r.current.Encrypt(ctx, plaintext)
	if err != nil {
		return nil, false, err
	}
	return sealed, true, nil
}

// open is data's plaintext, and whether the current key did not seal it. Its error is the current key's.
func (r *keyring) open(ctx context.Context, data []byte) (plaintext []byte, stale bool, err error) {
	plaintext, err = r.current.Decrypt(ctx, data)
	if err == nil {
		return plaintext, false, nil
	}
	if r.previous != nil {
		if old, perr := r.previous.Decrypt(ctx, data); perr == nil {
			return old, true, nil
		}
	}
	if r.plain && isObject(data) {
		return data, true, nil
	}
	return nil, false, err
}

// isObject reports whether data is a JSON object, as a stored object in plaintext is. A sealed one, random bytes, is
// none.
func isObject(data []byte) bool {
	return bytes.HasPrefix(data, []byte("{")) && json.Valid(data)
}
