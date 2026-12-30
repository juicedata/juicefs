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

/*
#cgo LDFLAGS: -ldl
#include "qat_lz4.h"
*/
import "C"

import (
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/hungys/go-lz4"
	"github.com/juicedata/juicefs/pkg/utils"
)

// LZ4 compression of blocks of at least qatMinSize bytes goes to Intel QAT
// (JFS_QAT_LZ4=0 turns it off); blocks above 1 MiB are sent as several
// requests. The output is a standard LZ4 block, so data stays readable without
// QAT. Blocks of up to 1 MiB are also decompressed on QAT (JFS_QAT_LZ4_DECOMP=0 turns it off).
// Hosts without qatlib or QAT devices use software LZ4. When every QAT
// instance in use is busy, blocks go to software instead of waiting.
const qatMinSize = 64 << 10

var (
	qatWanted       = os.Getenv("JFS_QAT_LZ4") != "0"
	qatDecompWanted = os.Getenv("JFS_QAT_LZ4_DECOMP") != "0"
	qatOnce         sync.Once
	qatInitDone     = make(chan struct{})
	qatComp         atomic.Bool
	qatDecomp       atomic.Bool
	logger          = utils.GetLogger("juicefs")
)

// qatInit runs in the background after the first LZ4 call: `juicefs mount -d`
// forks helper processes that never touch data and must not take QAT
// instances, and qatlib start-up takes seconds (DMA mappings), during which
// software LZ4 keeps serving.
func qatInit() {
	defer close(qatInitDone)
	want := 0
	if qatDecompWanted {
		want = 1
	}
	n := int(C.qlz4_init(1, C.int(want)))
	if n <= 0 {
		if n == -6 {
			logger.Warnf("QAT LZ4 unavailable (qatlib not installed), using software LZ4")
		} else {
			logger.Warnf("QAT LZ4 unavailable (init %d), using software LZ4", n)
		}
		return
	}
	qatComp.Store(true)
	d := int(C.qlz4_decomp_live())
	qatDecomp.Store(d > 0)
	logger.Infof("QAT LZ4 enabled: %d compression and %d decompression instances", n, d)
	if os.Getenv("JFS_QAT_LZ4_STATS") == "1" {
		go func() {
			for range time.Tick(30 * time.Second) {
				var s C.struct_qlz4_stats
				C.qlz4_get_stats(&s)
				logger.Infof("QAT LZ4 stats: compress ok %d (literals %d) fallback %d skipped %d, decompress ok %d fallback %d skipped %d, instances %d, busy %d",
					s.comp_ok, s.comp_raw, s.comp_fallback, qatSkipped.Load(), s.decomp_ok, s.decomp_fallback, qatDecompSkipped.Load(),
					C.qlz4_live(), qatBusy.Load())
			}
		}()
	}
}

// qatLZ4Compress compresses src on QAT; false leaves the block to software LZ4.
func qatLZ4Compress(dst, src []byte) (int, bool) {
	if !qatWanted || len(src) < qatMinSize || len(dst) == 0 {
		return 0, false
	}
	qatOnce.Do(func() { go qatInit() })
	if !qatComp.Load() {
		return 0, false
	}
	if !qatProbe(src) {
		qatSkipped.Add(1)
		return 0, false
	}
	n := int(C.qlz4_compress(unsafe.Pointer(&src[0]), C.int(len(src)), unsafe.Pointer(&dst[0]), C.int(len(dst))))
	if n > 0 {
		return n, true
	}
	if n == C.QLZ4_BUSY {
		qatBusy.Add(1)
	} else {
		qatCheckLive()
	}
	return 0, false
}

var qatBusy atomic.Uint64

// qatMerge turns hardware-format output (nil piece = kept as literals) into one
// LZ4 block as qatLZ4Compress does, without a QAT device; used by tests.
func qatMerge(dst, src []byte, pieces [][]byte) int {
	if len(dst) == 0 || len(src) == 0 || len(pieces) == 0 {
		return -1
	}
	var hw []byte
	lens := make([]C.int, len(pieces))
	for i, p := range pieces {
		if p == nil {
			lens[i] = -1
			continue
		}
		lens[i] = C.int(len(p))
		hw = append(hw, p...)
	}
	hw = append(hw, 0) // so &hw[0] exists when every piece is nil
	return int(C.qlz4_merge(unsafe.Pointer(&src[0]), C.int(len(src)), unsafe.Pointer(&hw[0]), &lens[0], C.int(len(lens)),
		unsafe.Pointer(&dst[0]), C.int(len(dst))))
}

// qatCheckLive turns QAT off for good once every instance has been retired.
func qatCheckLive() {
	if C.qlz4_live() == 0 && qatComp.Swap(false) {
		logger.Warnf("QAT LZ4: no usable QAT instance left, using software LZ4")
	}
}

const (
	qatProbeSize  = 1 << 10
	qatRecheckMax = 32
)

var (
	qatProbeOn       = true // tests turn it off to force QAT
	qatSkipped       atomic.Uint64
	qatDecompSkipped atomic.Uint64
	// After QAT fails on a block (most likely written by software LZ4), decode in
	// software and check blocks at gaps of 1, 2, 4 ... qatRecheckMax for data QAT
	// can decode again; the first one found goes back to QAT. The state is
	// process-wide, and races between callers only shift when the next check runs.
	qatDecompSW   atomic.Bool
	qatDecompGap  atomic.Int32 // blocks between checks, doubling up to qatRecheckMax
	qatDecompLeft atomic.Int32 // blocks until the next check
)

// qatProbe reports whether src looks compressible, from software LZ4 on two
// 1 KiB samples. Incompressible blocks cost more on QAT (DMA copies, polling)
// than on software LZ4, which skips through them quickly.
func qatProbe(src []byte) bool {
	if !qatProbeOn {
		return true
	}
	var buf [qatProbeSize + qatProbeSize/255 + 16]byte
	for _, off := range []int{len(src)/4 - qatProbeSize/2, len(src)/4*3 - qatProbeSize/2} {
		n, err := lz4.CompressDefault(src[off:off+qatProbeSize], buf[:])
		if err == nil && n > 0 && n < qatProbeSize*15/16 {
			return true
		}
	}
	return false
}

// qatLZ4Decompress decodes src on QAT; false leaves the block to software LZ4.
func qatLZ4Decompress(dst, src []byte) (int, bool) {
	if !qatWanted || !qatDecompWanted || len(dst) < qatMinSize || len(dst) > 1<<20 || len(src) == 0 {
		return 0, false
	}
	qatOnce.Do(func() { go qatInit() })
	if !qatDecomp.Load() {
		return 0, false
	}
	// Barely compressed blocks are mostly literals: software decoding is a near memcpy.
	if qatProbeOn && len(src) >= len(dst)/16*15 {
		qatDecompSkipped.Add(1)
		return 0, false
	}
	recheck := qatDecompSW.Load()
	if recheck {
		if qatDecompLeft.Add(-1) > 0 {
			qatDecompSkipped.Add(1)
			return 0, false
		}
		if C.qlz4_decodable(unsafe.Pointer(&src[0]), C.int(len(src))) == 0 {
			gap := min(2*qatDecompGap.Load(), qatRecheckMax)
			qatDecompGap.Store(gap)
			qatDecompLeft.Store(gap)
			qatDecompSkipped.Add(1)
			return 0, false
		}
	}
	n := int(C.qlz4_decompress(unsafe.Pointer(&src[0]), C.int(len(src)), unsafe.Pointer(&dst[0]), C.int(len(dst))))
	if n == C.QLZ4_BUSY {
		qatBusy.Add(1)
	} else if n != len(dst) {
		if C.qlz4_decomp_live() == 0 && qatDecomp.Swap(false) {
			logger.Warnf("QAT LZ4: no usable QAT decompression instance left, using software LZ4")
		}
		// the prefix scan can miss far offsets later in a block: keep backing off until QAT succeeds
		gap := int32(1)
		if recheck {
			gap = min(2*qatDecompGap.Load(), qatRecheckMax)
		}
		qatDecompGap.Store(gap)
		qatDecompLeft.Store(gap)
		qatDecompSW.Store(true)
	} else if recheck {
		qatDecompSW.Store(false)
	}
	// JuiceFS decodes whole blocks into exact-size buffers; anything else is redone in software.
	return n, n == len(dst)
}
