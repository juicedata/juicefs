//go:build security

package compress

import (
	"bytes"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var compressKnownIssues []securitytest.KnownIssue

// FuzzDecompressBounded fuzzes Zstd and LZ4 decompression on arbitrary untrusted
// compressed payloads, asserting no panics, bounded return counts, zero writes
// past len(dst) into spare slice capacity, and lossless Compress->Decompress.
func FuzzDecompressBounded(f *testing.F) {
	f.Add(uint8(0), []byte("hello compressed world"), uint16(64))
	f.Add(uint8(1), []byte("hello lz4 world"), uint16(64))
	f.Add(uint8(0), []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x58, 0x01, 0x00, 0x00}, uint16(0))
	f.Add(uint8(1), []byte{0x1f, 0x00, 0x01, 0x00, 0xff}, uint16(16))
	f.Add(uint8(0), []byte{}, uint16(8))

	algos := []string{"zstd", "lz4"}
	const guardSize = 32
	const guardByte = 0xA5

	f.Fuzz(func(t *testing.T, algoIdx uint8, payload []byte, dstLen uint16) {
		if len(payload) > 128<<10 {
			return
		}
		c := NewCompressor(algos[int(algoIdx)%len(algos)])

		securitytest.Run(t, compressKnownIssues, func() {
			// 1. Decompress untrusted bytes into a slice that has extra capacity filled
			// with guard bytes; Decompress must never overwrite bytes in backing[wantLen:].
			wantLen := int(dstLen) % (64 << 10)
			backing := make([]byte, wantLen+guardSize)
			for i := wantLen; i < len(backing); i++ {
				backing[i] = guardByte
			}
			dst := backing[:wantLen]

			n, err := c.Decompress(dst, payload)
			if err == nil && (n < 0 || n > wantLen) {
				securitytest.Violatef("%s.Decompress returned out-of-bounds length %d for len(dst)=%d", c.Name(), n, wantLen)
			}
			for i := wantLen; i < len(backing); i++ {
				if backing[i] != guardByte {
					securitytest.Violatef("%s.Decompress overwrote capacity past len(dst)=%d at index %d", c.Name(), wantLen, i)
				}
			}

			// 2. Round-trip Compress -> Decompress on payload.
			compBuf := make([]byte, c.CompressBound(len(payload)))
			cn, err := c.Compress(compBuf, payload)
			if err != nil {
				securitytest.Violatef("%s.Compress failed with CompressBound buffer: %v", c.Name(), err)
			}
			if len(payload) > 0 {
				out := make([]byte, len(payload))
				dn, err := c.Decompress(out, compBuf[:cn])
				if err != nil {
					securitytest.Violatef("%s round-trip Decompress failed: %v", c.Name(), err)
				}
				if !bytes.Equal(out[:dn], payload) {
					securitytest.Violatef("%s round-trip payload mismatch", c.Name())
				}
			}
		})
	})
}
