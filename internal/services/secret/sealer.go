package secret

import (
	"bytes"
	"encoding/hex"

	"github.com/pyvvo/funcd/api/fault"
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

// Sealer turns a Store's values into what the KV engine keeps, and back.
type Sealer struct {
	mode  Mode
	key   []byte
	print []byte
}

// NewSealer builds the sealer of mode; key is the 32-byte Secrets key, with ModeSealed only.
func NewSealer(mode Mode, key []byte) (Sealer, error) {
	const op = "secret.NewSealer"
	if (mode == ModeSealed) != (key != nil) {
		return Sealer{}, fault.Invalidf(op, "a Secrets key goes with sealed Stores, and only with them")
	}
	if key == nil {
		return Sealer{mode: mode}, nil
	}
	if _, err := aesgcm.NewAESEncryptor(key); err != nil {
		return Sealer{}, fault.Wrapf(err, fault.KindOf(err), op, "the Secrets key")
	}
	p, err := hex.DecodeString(envelope.Fingerprint(key))
	if err != nil || len(p) != printLen {
		return Sealer{}, fault.Internalf(op, "the Secrets key's fingerprint is not %d bytes", printLen)
	}
	return Sealer{mode: mode, key: bytes.Clone(key), print: p}, nil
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
	sealed, err := aesgcm.Seal(s.key, value, []byte(record))
	if err != nil {
		return nil, err
	}
	return append(append([]byte{frameSealed}, s.print...), sealed...), nil
}

// Open is the value stored at record. A server with a Secrets key opens sealed values only, and one without plain ones
// only, also while its Stores take no value, so a Backup copies what an earlier configuration left. Anything else is
// fault.Internal: its message names no value.
func (s Sealer) Open(record string, stored []byte) ([]byte, error) {
	const op = "secret.Open"
	if len(stored) == 0 {
		return nil, fault.Internalf(op, "the value at %q has no frame", record)
	}
	frame, rest := stored[0], stored[1:]
	switch {
	case frame == framePlain && s.mode != ModeSealed:
		return rest, nil
	case frame == framePlain:
		return nil, fault.Internalf(op, "the value at %q is in plaintext, and this server opens encrypted values only", record)
	case frame != frameSealed:
		return nil, fault.Internalf(op, "the value at %q has an unknown frame", record)
	case s.mode != ModeSealed:
		return nil, fault.Internalf(op, "the value at %q is encrypted, and this server has no Secrets key", record)
	case len(rest) < printLen || !bytes.Equal(rest[:printLen], s.print):
		return nil, fault.Internalf(op, "the value at %q is encrypted with another Secrets key", record)
	}
	value, err := aesgcm.Open(s.key, rest[printLen:], []byte(record))
	if err != nil {
		return nil, fault.Internalf(op, "the value at %q does not open: it was changed or moved", record)
	}
	return value, nil
}
