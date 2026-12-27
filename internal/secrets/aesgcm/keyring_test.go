package aesgcm_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pyvvo/funcd/api/fault"
	"github.com/pyvvo/funcd/internal/secrets/aesgcm"
)

func keyOf(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func sealedUnder(t *testing.T, key []byte, plaintext string) []byte {
	t.Helper()
	enc, err := aesgcm.NewAESEncryptor(key)
	require.NoError(t, err)
	out, err := enc.Encrypt(context.Background(), []byte(plaintext))
	require.NoError(t, err)
	return out
}

// ADR-0380 Decision 2: every write seals under the current key, and what the current key, the previous one or, when the
// server had none, no key left still opens. Reseal moves it under the current key, once.
func TestKeyringOpensUnderBothKeysAndSealsUnderTheCurrentOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const value = `{"kind":"Secret","spec":{"data":{"token":"c2VjcmV0"}}}`
	k1, k2, k3 := keyOf(1), keyOf(2), keyOf(3)
	from1, noKeyBefore, alone := aesgcm.Keys{Current: k2, Previous: k1}, aesgcm.Keys{Current: k2, PreviousNone: true}, aesgcm.Keys{Current: k2}
	for name, tc := range map[string]struct {
		keys           aesgcm.Keys
		stored         []byte
		opens, reseals bool
	}{
		"the current key's":                      {from1, sealedUnder(t, k2, value), true, false},
		"the previous key's":                     {from1, sealedUnder(t, k1, value), true, true},
		"another key's":                          {from1, sealedUnder(t, k3, value), false, false},
		"plaintext beside a previous key":        {from1, []byte(value), false, false},
		"plaintext, and the server had no key":   {noKeyBefore, []byte(value), true, true},
		"sealed, and the server had no key":      {noKeyBefore, sealedUnder(t, k2, value), true, false},
		"another key's, and there was none":      {noKeyBefore, sealedUnder(t, k3, value), false, false},
		"plaintext that is no object":            {noKeyBefore, []byte(`"secret"`), false, false},
		"plaintext cut short":                    {noKeyBefore, []byte(value[:20]), false, false},
		"the current key's, with no change":      {alone, sealedUnder(t, k2, value), true, false},
		"the previous key's, with no change":     {alone, sealedUnder(t, k1, value), false, false},
		"plaintext, with no change going on":     {alone, []byte(value), false, false},
		"a sealed value with one byte changed":   {from1, flipped(sealedUnder(t, k2, value)), false, false},
		"a previous value with one byte changed": {from1, flipped(sealedUnder(t, k1, value)), false, false},
	} {
		ring, err := aesgcm.NewKeyring(tc.keys)
		require.NoError(t, err, name)
		got, err := ring.Decrypt(ctx, tc.stored)
		out, changed, rerr := ring.Reseal(ctx, tc.stored)
		if !tc.opens {
			require.Equal(t, fault.Invalid, fault.KindOf(err), name)
			require.Equal(t, fault.Invalid, fault.KindOf(rerr), name)
			require.False(t, changed, name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, value, string(got), name)
		require.NoError(t, rerr, name)
		require.Equal(t, tc.reseals, changed, name)
		only, err := aesgcm.NewAESEncryptor(k2)
		require.NoError(t, err, name)
		got, err = only.Decrypt(ctx, out)
		require.NoError(t, err, "%s: the current key alone opens what Reseal returns", name)
		require.Equal(t, value, string(got), name)
		_, again, err := ring.Reseal(ctx, out)
		require.NoError(t, err, name)
		require.False(t, again, "%s: a second pass changes nothing", name)
	}

	ring, err := aesgcm.NewKeyring(from1)
	require.NoError(t, err)
	sealed, err := ring.Encrypt(ctx, []byte(value))
	require.NoError(t, err)
	only, err := aesgcm.NewAESEncryptor(k2)
	require.NoError(t, err)
	_, err = only.Decrypt(ctx, sealed)
	require.NoError(t, err, "a write during the change is under the current key")
}

func flipped(b []byte) []byte {
	b[len(b)-1] ^= 1
	return b
}

// ADR-0380 Decision 1: keys that describe no change are refused.
func TestKeyringRefusesKeysThatMakeNoSense(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string]aesgcm.Keys{
		"no key at all":                {},
		"a previous key alone":         {Previous: keyOf(1)},
		"no previous key, and no key":  {PreviousNone: true},
		"a previous key, and none":     {Current: keyOf(2), Previous: keyOf(1), PreviousNone: true},
		"the same key twice":           {Current: keyOf(2), Previous: keyOf(2)},
		"a previous key of 16 bytes":   {Current: keyOf(2), Previous: keyOf(1)[:16]},
		"a current key of 16 bytes":    {Current: keyOf(2)[:16]},
		"a previous key of zero bytes": {Current: keyOf(2), Previous: []byte{}},
	} {
		_, err := aesgcm.NewKeyring(keys)
		require.Equal(t, fault.Invalid, fault.KindOf(err), "%s: %v", name, err)
	}
	require.False(t, aesgcm.Keys{Current: keyOf(2)}.Replacing())
	require.True(t, aesgcm.Keys{Current: keyOf(2), Previous: keyOf(1)}.Replacing())
	require.True(t, aesgcm.Keys{Current: keyOf(2), PreviousNone: true}.Replacing())
}
