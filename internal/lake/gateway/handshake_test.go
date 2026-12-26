package gateway

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/pyvvo/funcd/api/types/v1alpha1"
)

// goldenToken is the token embedded in testdata/handshake_golden.bin, a Quack handshake frame captured from a DuckDB
// 2.0.0 client (ADR-0263 Decision 7).
const goldenToken = "GOLDENTOKEN013"

// goldenHeaderLen is the length of the captured frame's header: its query number, 4, is one byte.
const goldenHeaderLen = 8

// TestSwapHandshakeToken round-trips the captured Quack handshake frame (ADR-0137 spike fixture): it
// extracts the caller token, swaps it for a longer AND a shorter token (the length-prefix fixup), and
// confirms a non-handshake body yields ok=false (fail-closed, forwarded unchanged).
func TestSwapHandshakeToken(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(filepath.Join("testdata", "handshake_golden.bin"))
	require.NoError(t, err)

	// extract: the golden frame's token field is decoded to the captured token.
	_, caller, ok := swapHandshakeToken(golden, "ignored")
	require.True(t, ok, "the golden frame is a token-bearing handshake")
	require.Equal(t, goldenToken, caller, "the token field decodes to the captured token")

	// swap to a LONGER token and back — a different-length token round-trips via the length-prefix fixup.
	longer := "A-MUCH-LONGER-REPLACEMENT-ENGINE-TOKEN"
	rewritten, caller2, ok := swapHandshakeToken(golden, longer)
	require.True(t, ok)
	require.Equal(t, goldenToken, caller2, "extraction is unaffected by the replacement length")
	_, back, ok := swapHandshakeToken(rewritten, "x")
	require.True(t, ok, "the rewritten frame is still a valid handshake")
	require.Equal(t, longer, back, "the swapped-in longer token is what the engine now sees")

	// swap to a SHORTER token — the trailing fields must be preserved after the shorter value.
	shorter := "s"
	rewritten2, _, ok := swapHandshakeToken(golden, shorter)
	require.True(t, ok)
	_, back2, ok := swapHandshakeToken(rewritten2, "x")
	require.True(t, ok)
	require.Equal(t, shorter, back2)
	// the bytes AFTER the token field (the opaque trailing fields) survive the shorter swap verbatim.
	origTail := golden[goldenHeaderLen+3+len(goldenToken):]
	newTail := rewritten2[goldenHeaderLen+3+len(shorter):]
	require.Equal(t, origTail, newTail, "opaque trailing fields are preserved across a length-changing swap")

	// a >=128-byte token (every JWT is) uses a 2-BYTE LEB128 varint length — the case the 14-byte golden
	// fixture cannot cover and the live dev demo caught (a fixed-width parse mis-reads the varint's 2nd byte
	// as token data). Build it with makeHandshake (the real varint framing) and round-trip it.
	longTok := strings.Repeat("j", 200) // > 127 ⇒ a 2-byte varint length
	longFrame := makeHandshake(longTok)
	_, gotLong, ok := swapHandshakeToken(longFrame, "x")
	require.True(t, ok, "a handshake with a >=128-byte (2-byte-varint) token parses")
	require.Equal(t, longTok, gotLong, "the >=128-byte token decodes exactly via the varint length, not a fixed width")

	// the longest Identity lake token (a 63/63 owner) round-trips both ways.
	maxTok := IdentityLakeToken(v1.NamespaceName(strings.Repeat("n", 63)), v1.ObjectName(strings.Repeat("o", 63)), strings.Repeat("r", randomPartLen))
	require.Len(t, maxTok, 255)
	_, gotMax, ok := swapHandshakeToken(makeHandshake(maxTok), "x")
	require.True(t, ok, "a handshake with a 255-byte token parses")
	require.Equal(t, maxTok, gotMax)
	swappedMax, _, ok := swapHandshakeToken(golden, maxTok)
	require.True(t, ok)
	_, backMax, ok := swapHandshakeToken(swappedMax, "x")
	require.True(t, ok)
	require.Equal(t, maxTok, backMax, "a 255-byte token swapped in is what the engine sees")

	// a non-handshake body ⇒ ok=false, body returned unchanged (fail-closed).
	notHandshake := []byte("not-a-handshake")
	out, caller3, ok := swapHandshakeToken(notHandshake, "engine")
	require.False(t, ok, "a body that is not the token-bearing handshake is not swapped")
	require.Empty(t, caller3)
	require.Equal(t, notHandshake, out, "a non-handshake body is returned unchanged for opaque forwarding")
}

// TestSwapHandshakeToken_AnyQueryNumber: the header before the token field holds the client's query number, a varint of 1
// to 10 bytes, so the token field moves as a client goes on.
func TestSwapHandshakeToken_AnyQueryNumber(t *testing.T) {
	t.Parallel()
	golden, err := os.ReadFile(filepath.Join("testdata", "handshake_golden.bin"))
	require.NoError(t, err)

	for _, query := range []uint64{0, 127, 128, 16383, 16384, math.MaxUint64} { // the last is DuckDB's "no number"
		frame := append(binary.AppendUvarint(bytes.Clone(golden[:5]), query), golden[6:]...)
		rewritten, caller, ok := swapHandshakeToken(frame, "the-engine-token")
		require.True(t, ok, "query number %d", query)
		require.Equal(t, goldenToken, caller)
		want := bytes.Replace(frame, []byte("\x0e"+goldenToken), []byte("\x10the-engine-token"), 1)
		require.Equal(t, want, rewritten, "only the token field changes")
	}
}

// TestSwapHandshakeToken_OnlyAConnectionRequest: other messages hold text, such as a statement, where a connection
// request holds its token, so the engine token is written into no other message.
func TestSwapHandshakeToken_OnlyAConnectionRequest(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"a statement on a connection":        "\x01\x00\x03\x02\x00\x04conn\x03\x00\x05\xff\xff\x01\x00\x08SELECT 1\xff\xff",
		"a statement without its connection": "\x01\x00\x03\x03\x00\x05\xff\xff\x01\x00\x08SELECT 1\xff\xff",
		"a header cut in its query number":   "\x01\x00\x01\x03\x00\x80",
		"a query number past 64 bits":        "\x01\x00\x01\x03\x00\xff\xff\xff\xff\xff\xff\xff\xff\xff\xff\x01\xff\xff\x01\x00\x05token\xff\xff",
		"a field after the query number":     "\x01\x00\x01\x03\x00\x05\x04\x00\x01\x00\x05token\xff\xff",
	} {
		out, caller, ok := swapHandshakeToken([]byte(body), "the-engine-token")
		require.False(t, ok, name)
		require.Empty(t, caller, name)
		require.Equal(t, body, string(out), name)
	}
}

// TestSwapHandshakeToken_LengthBeyondTheBody: a token that claims to be longer than the body is no handshake, also when
// its length overflows an int.
func TestSwapHandshakeToken_LengthBeyondTheBody(t *testing.T) {
	t.Parallel()
	for _, length := range []uint64{6, math.MaxInt64, math.MaxUint64} {
		body := binary.AppendUvarint([]byte("\x01\x00\x01\x03\x00\x01\xff\xff\x01\x00"), length)
		body = append(body, "token"...)
		out, caller, ok := swapHandshakeToken(body, "the-engine-token")
		require.False(t, ok, "length %d", length)
		require.Empty(t, caller)
		require.Equal(t, body, out)
	}
}
