//go:build qat

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package compress

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/hungys/go-lz4"
)

// QAT decompression was set up at init; checked once so a device fault later still fails the tests.
var qatTestDecomp bool

func qatOrSkip(t testing.TB) {
	if !qatWanted {
		t.Skip("JFS_QAT_LZ4=0")
	}
	qatOnce.Do(func() { go qatInit() })
	<-qatInitDone
	if !qatComp.Load() {
		t.Skip("no usable QAT compression instance")
	}
	qatTestDecomp = qatDecompWanted && qatDecomp.Load()
}

// Text-like data with long repeats and a zero run, so every LZ4 sequence type
// and hardware block boundary shows up.
func qatTestData(size int) []byte {
	words := []string{"juicefs ", "chunk ", "slice ", "block ", "object ", "storage ", "metadata ", "\n"}
	r := rand.New(rand.NewSource(int64(size)))
	var b bytes.Buffer
	for b.Len() < size {
		switch r.Intn(10) {
		case 0:
			b.Write(make([]byte, r.Intn(4096)))
		case 1:
			if b.Len() > 0 {
				off := r.Intn(b.Len())
				b.Write(b.Bytes()[off : off+r.Intn(b.Len()-off)%2048])
			}
		default:
			b.WriteString(words[r.Intn(len(words))])
		}
	}
	return b.Bytes()[:size]
}

func TestQATLZ4Interop(t *testing.T) {
	qatOrSkip(t)
	// blocks above 1 MiB are split into several requests
	for _, size := range []int{qatMinSize, 1 << 20, 4 << 20, 3<<20 + 12345} {
		qatRoundTrip(t, qatTestData(size))
	}
}

// Random data is left to software LZ4 by the probe; forced onto QAT
// it comes back as hundreds of all-literal blocks and must be stored as
// literals, not fall back to software.
func TestQATLZ4Incompressible(t *testing.T) {
	qatOrSkip(t)
	r := rand.New(rand.NewSource(1))
	defer func() { qatProbeOn = true }()
	for _, size := range []int{256 << 10, 1 << 20, 4 << 20} {
		src := make([]byte, size)
		r.Read(src)
		dst := make([]byte, lz4.CompressBound(size))
		qatProbeOn = true
		if _, ok := qatLZ4Compress(dst, src); ok {
			t.Fatalf("size %d: random data should be left to software LZ4", size)
		}
		qatProbeOn = false
		qatRoundTrip(t, src)
		// compressible runs 512 KiB apart: > 128 all-literal hardware blocks in
		// a row must still merge (MAX_SEGS)
		for off := 0; off+16384 <= size; off += 512 << 10 {
			copy(src[off:off+16384], qatTestData(16384))
		}
		if n, ok := qatLZ4Compress(dst, src); !ok || n >= size {
			t.Fatalf("size %d: mixed data should be merged, not stored: n=%d ok=%v", size, n, ok)
		}
		qatRoundTrip(t, src)
	}
	qatProbeOn = true
	if !qatProbe(qatTestData(1 << 20)) {
		t.Fatal("compressible data should go to QAT")
	}
}

func qatRoundTrip(t *testing.T, src []byte) {
	t.Helper()
	size := len(src)
	dst := make([]byte, lz4.CompressBound(size))
	n, ok := qatLZ4Compress(dst, src)
	if !ok {
		t.Fatalf("size %d: QAT compression failed", size)
	}
	// The output must be a standard LZ4 block that software clients can read.
	out := make([]byte, size)
	m, err := lz4.DecompressSafe(dst[:n], out)
	if err != nil || m != size || !bytes.Equal(out, src) {
		t.Fatalf("size %d: liblz4 cannot decode QAT output: n=%d err=%v", size, m, err)
	}
	if qatTestDecomp && size <= 1<<20 && n < size/16*15 {
		qatDecompSW.Store(false)
		clear(out)
		if m, ok = qatLZ4Decompress(out, dst[:n]); !ok || m != size || !bytes.Equal(out, src) {
			t.Fatalf("size %d: QAT cannot decode its own output: n=%d ok=%v", size, m, ok)
		}
	}
	// Blocks written by software clients stay readable whichever path decodes them.
	n, _ = lz4.CompressDefault(src, dst)
	clear(out)
	if m, err = (LZ4{}).Decompress(out, dst[:n]); err != nil || m != size || !bytes.Equal(out, src) {
		t.Fatalf("size %d: decompressing liblz4 output: n=%d err=%v", size, m, err)
	}
}

func TestQATLZ4SmallBlocksUseSoftware(t *testing.T) {
	qatOrSkip(t)
	src := qatTestData(qatMinSize - 1)
	if _, ok := qatLZ4Compress(make([]byte, len(src)*2), src); ok {
		t.Fatal("blocks below qatMinSize should not be sent to QAT")
	}
	testCompress(t, NewCompressor("lz4"))
}

// A long literal run merged into a match needs many length bytes; a short dst must fail, not overflow.
func TestQATLZ4ShortDst(t *testing.T) {
	qatOrSkip(t)
	defer func() { qatProbeOn = true }()
	qatProbeOn = false
	r := rand.New(rand.NewSource(3))
	one := qatTestData(1 << 20)
	r.Read(one[100<<10 : 300<<10])
	multi := qatTestData(4 << 20)
	r.Read(multi[900<<10 : 1200<<10]) // literal run across the first request boundary
	r.Read(multi[3<<20:])             // last request incompressible: long final literals
	for _, src := range [][]byte{one, multi} {
		n, ok := qatLZ4Compress(make([]byte, lz4.CompressBound(len(src))), src)
		if !ok {
			t.Fatalf("size %d: QAT compression failed", len(src))
		}
		for _, short := range []int{0, 1, 16, 100, 1000, 5000, n - 1} {
			capacity := n - short
			buf := bytes.Repeat([]byte{0xA5}, capacity+64)
			m, ok := qatLZ4Compress(buf[:capacity], src)
			if ok != (short == 0) {
				t.Fatalf("size %d, dst %d bytes short: ok=%v", len(src), short, ok)
			}
			for i := capacity; i < len(buf); i++ {
				if buf[i] != 0xA5 {
					t.Fatalf("size %d, dst %d bytes short: wrote past dst at %d", len(src), short, i-capacity)
				}
			}
			if ok {
				out := make([]byte, len(src))
				if d, err := lz4.DecompressSafe(buf[:m], out); err != nil || d != len(src) || !bytes.Equal(out, src) {
					t.Fatalf("size %d: exact-size dst does not decode: n=%d err=%v", len(src), d, err)
				}
			}
		}
	}
}

// Software vs QAT LZ4 on any file cut into 1 MiB and 4 MiB (the default
// --block-size) blocks, as JuiceFS stores them; decompression for 1 MiB blocks:
//
//	PAYLOAD=<file> go test -tags qat -run '^$' -bench QATLZ4Corpus -cpu 1,16 ./pkg/compress
func BenchmarkQATLZ4Corpus(b *testing.B) {
	data, err := os.ReadFile(os.Getenv("PAYLOAD"))
	if err != nil || len(data) < 4<<20 {
		b.Skip("set PAYLOAD to a file of at least 4 MiB")
	}
	qatOrSkip(b)
	for _, bs := range []int{1 << 20, 4 << 20} {
		blocks := make([][]byte, len(data)/bs)
		for i := range blocks {
			blocks[i] = data[i*bs : (i+1)*bs]
		}
		for _, c := range []struct {
			name     string
			compress func(dst, src []byte) (int, error)
		}{
			{"sw", func(dst, src []byte) (int, error) { return lz4.CompressDefault(src, dst) }},
			{"qat", LZ4{}.Compress},
		} {
			total := 0
			packed := make([][]byte, len(blocks))
			for i, blk := range blocks {
				dst := make([]byte, lz4.CompressBound(bs))
				n, err := c.compress(dst, blk)
				if err != nil {
					b.Fatal(err)
				}
				packed[i] = dst[:n]
				total += n
			}
			ratio := float64(len(blocks)*bs) / float64(total)
			b.Run(fmt.Sprintf("%dM/%s", bs>>20, c.name), func(b *testing.B) {
				qatCorpusRun(b, bs, len(blocks), ratio, func(i int, buf []byte) error {
					_, err := c.compress(buf, blocks[i])
					return err
				})
			})
			if bs > 1<<20 || c.name != "qat" {
				continue
			}
			for _, d := range []struct {
				name       string
				decompress func(dst, src []byte) (int, error)
			}{
				{"sw", func(dst, src []byte) (int, error) { return lz4.DecompressSafe(src, dst) }},
				{"qat", LZ4{}.Decompress},
			} {
				b.Run(fmt.Sprintf("%dM/%s-decompress", bs>>20, d.name), func(b *testing.B) {
					qatCorpusRun(b, bs, len(blocks), ratio, func(i int, buf []byte) error {
						_, err := d.decompress(buf[:bs], packed[i])
						return err
					})
				})
			}
			// reading blocks written by software clients
			swPacked := make([][]byte, len(blocks))
			swTotal := 0
			for i, blk := range blocks {
				dst := make([]byte, lz4.CompressBound(bs))
				n, _ := lz4.CompressDefault(blk, dst)
				swPacked[i] = dst[:n]
				swTotal += n
			}
			swRatio := float64(len(blocks)*bs) / float64(swTotal)
			b.Run(fmt.Sprintf("%dM/sw-decompress-sw-written", bs>>20), func(b *testing.B) {
				qatCorpusRun(b, bs, len(blocks), swRatio, func(i int, buf []byte) error {
					_, err := lz4.DecompressSafe(swPacked[i], buf[:bs])
					return err
				})
			})
			b.Run(fmt.Sprintf("%dM/qat-decompress-sw-written", bs>>20), func(b *testing.B) {
				qatCorpusRun(b, bs, len(blocks), swRatio, func(i int, buf []byte) error {
					_, err := LZ4{}.Decompress(buf[:bs], swPacked[i])
					return err
				})
			})
		}
	}
}

// Reports throughput (MB/s), process CPU per block and the compression ratio.
func qatCorpusRun(b *testing.B, bs, nblocks int, ratio float64, op func(i int, buf []byte) error) {
	var next atomic.Int64
	var ru0, ru1 syscall.Rusage
	b.SetBytes(int64(bs))
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru0)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, lz4.CompressBound(bs))
		for pb.Next() {
			if err := op(int(next.Add(1))%nblocks, buf); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.StopTimer()
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru1)
	cpu := syscall.TimevalToNsec(ru1.Utime) - syscall.TimevalToNsec(ru0.Utime) +
		syscall.TimevalToNsec(ru1.Stime) - syscall.TimevalToNsec(ru0.Stime)
	b.ReportMetric(float64(cpu)/float64(b.N), "cpu-ns/op")
	b.ReportMetric(ratio, "ratio")
}
