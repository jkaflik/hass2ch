package backfill

import (
	"encoding/binary"
	"encoding/hex"
)

const crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// encodeULID converts Home Assistant's 16-byte binary ULID representation to
// the 26-character Crockford base32 string used in the websocket API payloads.
func encodeULID(b []byte) string {
	if len(b) != 16 {
		return ""
	}

	hi := binary.BigEndian.Uint64(b[:8])
	lo := binary.BigEndian.Uint64(b[8:])

	var out [26]byte
	for i := 25; i >= 1; i-- {
		out[i] = crockfordAlphabet[lo&0x1f]
		lo = (lo >> 5) | (hi << 59)
		hi >>= 5
	}
	out[0] = crockfordAlphabet[hi&0x07]

	return string(out[:])
}

// encodeUUIDHex converts Home Assistant's 16-byte binary UUID to the 32-character
// lowercase hex string used in state contexts.
func encodeUUIDHex(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return hex.EncodeToString(b)
}
