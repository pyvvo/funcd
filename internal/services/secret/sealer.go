package secret

import (
	"encoding/hex"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/backup"
	"github.com/pyvvo/funcd/internal/backup/envelope"
	"github.com/pyvvo/funcd/internal/secrets"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
)

// Mode is how Stores keep their values on this server, one per row of ADR-0379 Decision 5.
type Mode int

const (
	// ModeNoKey takes no value: the server has no Secrets key, and its configuration allows no plaintext.
	ModeNoKey Mode = iota
	// ModeKVInMemory takes no value: the KV engine would lose it at a stop, while the Store's object stays.
	ModeKVInMemory
	// ModeSealed seals each value under the Secrets key.
	ModeSealed
	// ModePlain keeps values in plaintext, as the server's configuration allows.
	ModePlain
	// ModeMemory keeps values as they are: neither the object nor the value reaches a disk.
	ModeMemory
)

// The reasons a Store takes no value (ADR-0379 Decision 5).
const (
	ReasonEncryptionKeyMissing = "EncryptionKeyMissing"
	ReasonKVInMemory           = "KVInMemory"
)

// blocked is why a Store takes no value in mode m, and what to set; "" when it takes them.
func (m Mode) blocked() (reason, message string) {
	switch m {
	case ModeNoKey:
		return ReasonEncryptionKeyMissing, "the server has no key to encrypt a Store's values with: set secrets.encryptionKeyFile, " +
			"or secrets.allowUnencryptedStores: true to keep them in plaintext"
	case ModeKVInMemory:
		return ReasonKVInMemory, "the KV engine keeps its data in memory, so a restart would lose a Store's values: set kvstore.engine: badger"
	}
	return "", ""
}

// The first byte of a stored value (ADR-0379 Decision 4).
const (
	framePlain  = 0x00
	frameSealed = 0x01
)

const (
	// printLen is the length of a key's fingerprint in a frame (ADR-0204).
	printLen = 8
	// sealedOverhead is what a sealed value adds to its length: the frame, the fingerprint, the nonce and the tag.
	sealedOverhead = 1 + printLen + 12 + 16
)

// Sealer turns a Store's values into what the KV engine keeps, and back. While the operator replaces the Secrets key, it
// also opens what the previous one sealed, or the plaintext of a server that had none (ADR-0380 Decision 2).
type Sealer struct {
	mode  Mode
	keys  aesgcm.Keys
	named backup.Keys // keys, by the names that frames and manifests give them
	print []byte      // the current key's fingerprint, as a frame holds it
}

// NewSealer builds the sealer of mode; it uses keys with ModeSealed only.
func NewSealer(mode Mode, keys aesgcm.Keys) (Sealer, error) {
	const op = "secret.NewSealer"
	if mode != ModeSealed {
		return Sealer{mode: mode}, nil
	}
	if keys.Current == nil {
		return Sealer{}, fault.Invalidf(op, "sealed Stores need a Secrets key")
	}
	if err := keys.Check(op); err != nil {
		return Sealer{}, err
	}
	named := envelope.SecretsKeys(keys)
	p, err := hex.DecodeString(named.SecretsKey)
	if err != nil || len(p) != printLen {
		return Sealer{}, fault.Internalf(op, "the Secrets key's fingerprint is not %d bytes", printLen)
	}
	return Sealer{mode: mode, keys: keys, named: named, print: p}, nil
}

// keyOf is the key that stored's frame names, as a backup's manifest names one: a fingerprint, or backup.NoSecretsKey for
// a value in plaintext; "" when the frame names none, so no key opens it.
func keyOf(stored []byte) string {
	switch {
	case len(stored) > 0 && stored[0] == framePlain:
		return backup.NoSecretsKey
	case len(stored) > printLen && stored[0] == frameSealed:
		return hex.EncodeToString(stored[1 : 1+printLen])
	}
	return ""
}

// Ready is ErrStoreNotReady, naming the reason, while Stores take no value.
func (s Sealer) Ready(op string) error {
	if reason, message := s.mode.blocked(); reason != "" {
		return secrets.ErrStoreNotReady.Errorf(op, "%s: %s", reason, message)
	}
	return nil
}

// Seal is value as the KV engine keeps it at record: 0x01, the key's fingerprint and the value sealed with record as
// additional data, so it opens nowhere else; or 0x00 and the value, where the server keeps plaintext.
func (s Sealer) Seal(record string, value []byte) ([]byte, error) {
	const op = "secret.Seal"
	if err := s.Ready(op); err != nil {
		return nil, err
	}
	if s.mode != ModeSealed {
		return append([]byte{framePlain}, value...), nil
	}
	sealed, err := aesgcm.Seal(s.keys.Current, value, []byte(record))
	if err != nil {
		return nil, err
	}
	return append(append([]byte{frameSealed}, s.print...), sealed...), nil
}

// Open is the value stored at record. A server with a Secrets key opens what that key or the previous one sealed, and
// plaintext only when it had no key before. One without a key opens plaintext only, also while its Stores take no value,
// so a Backup copies what an earlier configuration left. Anything else is fault.Internal: its message names no value.
func (s Sealer) Open(record string, stored []byte) ([]byte, error) {
	const op = "secret.Open"
	name := keyOf(stored)
	key := s.keys.Current
	switch {
	case name == "":
		return nil, fault.Internalf(op, "the value at %q has a frame that names no key", record)
	case name == backup.NoSecretsKey && (s.mode != ModeSealed || s.keys.PreviousNone):
		return stored[1:], nil
	case name == backup.NoSecretsKey:
		return nil, fault.Internalf(op, "the value at %q is in plaintext, and this server opens encrypted values only", record)
	case s.mode != ModeSealed:
		return nil, fault.Internalf(op, "the value at %q is encrypted, and this server has no Secrets key", record)
	case name == s.named.PreviousSecretsKey:
		key = s.keys.Previous
	case name != s.named.SecretsKey:
		return nil, fault.Internalf(op, "the value at %q is encrypted with another Secrets key", record)
	}
	value, err := aesgcm.Open(key, stored[1+printLen:], []byte(record))
	if err != nil {
		return nil, fault.Internalf(op, "the value at %q does not open: it was changed or moved", record)
	}
	return value, nil
}

// stale reports whether stored still needs the key that the current one replaces.
func (s Sealer) stale(stored []byte) bool {
	return s.named.PreviousSecretsKey != "" && keyOf(stored) == s.named.PreviousSecretsKey
}

// Reseal is stored, the value kept for record, sealed under the current key, and whether that changed it. Its error is a
// value that needs the previous key and does not open.
func (s Sealer) Reseal(record string, stored []byte) (out []byte, changed bool, err error) {
	if !s.stale(stored) {
		return stored, false, nil
	}
	value, err := s.Open(record, stored)
	if err != nil {
		return stored, false, err
	}
	out, err = s.Seal(record, value)
	return out, err == nil, err
}

// Copy is stored as the quarantine keeps or returns it: a copy written under the previous key could land behind a change
// of the key that has listed its values already (ADR-0380 Decision 5). A value that does not open moves as it is.
func (s Sealer) Copy(record string, stored []byte) ([]byte, error) {
	if !s.stale(stored) {
		return stored, nil
	}
	value, err := s.Open(record, stored)
	if err != nil {
		return stored, nil //nolint:nilerr // its reads fail wherever it is kept
	}
	return s.Seal(record, value)
}
