package gateway

import (
	"bytes"
	"encoding/binary"
)

// tokenFieldID is the Quack handshake TLV field id of the token: the FIRST field after the header, framed
// <id:1=0x01><0x00><uvarint len><value> (ADR-0137 feasibility spike; unchanged in DuckDB 2.0.0, ADR-0263).
const tokenFieldID = 0x01

// A handshake is a Quack connection request. Its header is requestHeader (the message type, 1, then the id of the
// next field), the client's query number and headerEnd. The number is a uvarint, so the header grows by a byte at
// the client's query 128, 16384 and so on.
const (
	requestHeader = "\x01\x00\x01\x03\x00"
	headerEnd     = "\xff\xff"
)

// tokenHdrLen is the token field header before its length: the id byte (0x01) + a constant 0x00 byte.
const tokenHdrLen = 2

// requestHeaderLen returns the length of body's header when body is a connection request. Any other message holds
// text, such as a statement, where a connection request holds its token, so it is never read as one (ok=false).
func requestHeaderLen(body []byte) (n int, ok bool) {
	rest, ok := bytes.CutPrefix(body, []byte(requestHeader))
	if !ok {
		return 0, false
	}
	_, n = binary.Uvarint(rest)
	if n <= 0 || !bytes.HasPrefix(rest[n:], []byte(headerEnd)) {
		return 0, false
	}
	return len(requestHeader) + n + len(headerEnd), true
}

// swapHandshakeToken decodes the Quack handshake's token field (the first field after the header, id 0x01),
// returns the caller token, and rewrites the body to carry newToken. The token length is an UNSIGNED LEB128
// VARINT (encoding/binary.Uvarint) — 1 byte for a value < 128, 2 for >= 128 — so it MUST be decoded, not
// read at a fixed width: a JWT (always >= 128 bytes) uses a 2-byte length, and a fixed-width parse mis-reads
// the varint's second byte as token data. ok=false ⇒ the body is NOT the token-bearing handshake (a shape
// mismatch or a session-id-keyed follow-up); the original body is returned unchanged so the caller forwards
// it opaquely — FAIL-CLOSED, since an un-swapped body still carries the caller's token (≠ the shared engine
// token), which the engine rejects; no un-authorized request can smuggle the engine token.
func swapHandshakeToken(body []byte, newToken string) (rewritten []byte, callerToken string, ok bool) {
	headerLen, ok := requestHeaderLen(body)
	// Need the header + the 2-byte token-field header (id 0x01, then 0x00) to even parse.
	if !ok || len(body) < headerLen+tokenHdrLen || body[headerLen] != tokenFieldID || body[headerLen+1] != 0x00 {
		return body, "", false
	}
	tlen64, n := binary.Uvarint(body[headerLen+tokenHdrLen:])
	if n <= 0 { // 0 ⇒ buffer too small for the varint; <0 ⇒ varint overflow
		return body, "", false
	}
	valStart := headerLen + tokenHdrLen + n
	tlen := int(tlen64)
	if tlen < 0 || valStart+tlen > len(body) {
		return body, "", false
	}
	callerToken = string(body[valStart : valStart+tlen])

	nt := []byte(newToken)
	var lenBuf [binary.MaxVarintLen64]byte
	ln := binary.PutUvarint(lenBuf[:], uint64(len(nt)))
	out := make([]byte, 0, valStart-n+ln+len(nt)+(len(body)-(valStart+tlen)))
	out = append(out, body[:headerLen+tokenHdrLen]...) // header + id (0x01) + 0x00
	out = append(out, lenBuf[:ln]...)                  // the new token length as a uvarint
	out = append(out, nt...)                           // the swapped token
	out = append(out, body[valStart+tlen:]...)         // remaining fields, verbatim
	return out, callerToken, true
}
