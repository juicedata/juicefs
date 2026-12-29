//go:build security

package vfs

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/securitytest"
)

var vfsKnownIssues []securitytest.KnownIssue

type noopSecReader struct{ DataReader }

func (noopSecReader) Open(Ino, uint64) FileReader    { return nil }
func (noopSecReader) Truncate(Ino, uint64)           {}
func (noopSecReader) Invalidate(Ino, uint64, uint64) {}
func (noopSecReader) Close()                         {}

type noopSecWriter struct{ DataWriter }

func (noopSecWriter) Open(Ino, uint64, uint8) FileWriter { return nil }

// FuzzVFSLoadAllHandles fuzzes VFS handle state deserialization from JSON files,
// checking no panics, bounded memory, and handleIno <-> handles consistency.
func FuzzVFSLoadAllHandles(f *testing.F) {
	f.Add([]byte(`{"Handler":{"2":{"Inode":10,"Length":4096,"Flags":2,"Data":"616263"}},"NextFh":3}`))
	f.Add([]byte(`{"Handler":{"4":{"Inode":9223372036854775800,"Length":0,"Flags":0,"Data":"zz"}},"NextFh":5}`))
	f.Add([]byte(`{"Handler":{},"NextFh":1}`))
	f.Add([]byte(`not-json`))

	dir := f.TempDir()

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		statePath := filepath.Join(dir, "vfs_state.json")
		if err := os.WriteFile(statePath, raw, 0600); err != nil {
			t.Fatalf("write state file: %v", err)
		}

		v := &VFS{
			Conf:      &Config{Meta: meta.DefaultConf()},
			reader:    noopSecReader{},
			writer:    noopSecWriter{},
			handles:   make(map[Ino][]*handle),
			handleIno: make(map[uint64]Ino),
			nextfh:    1,
		}

		securitytest.Run(t, vfsKnownIssues, func() {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)

			err := v.loadAllHandles(statePath)

			runtime.ReadMemStats(&after)
			if grow := after.TotalAlloc - before.TotalAlloc; grow > (32<<20)+32*uint64(len(raw)) {
				securitytest.Violatef("unbounded allocation in loadAllHandles: %d MiB for %d bytes", grow>>20, len(raw))
			}

			// Clean up any accesslog reader registered for logInode handles.
			v.hanleM.Lock()
			defer v.hanleM.Unlock()
			for fh, ino := range v.handleIno {
				found := false
				for _, h := range v.handles[ino] {
					if h.fh == fh {
						found = true
						break
					}
				}
				if !found {
					securitytest.Violatef("handleIno[%d]=%d missing from handles[%d] (err=%v)", fh, ino, ino, err)
				}
				if ino == logInode {
					closeAccessLog(fh)
				}
			}
		})
	})
}

// FuzzVFSCalcObjects fuzzes slice-to-object range calculation across block
// sizes, hash prefixes, and slice offsets/lengths, checking exact byte coverage.
func FuzzVFSCalcObjects(f *testing.F) {
	f.Add(true, uint16(4096), uint64(12345), uint32(8<<20), uint32(1024), uint32(4<<20))
	f.Add(false, uint16(64), uint64(1), uint32(100000), uint32(0), uint32(100000))
	f.Add(true, uint16(1024), uint64(0), uint32(4096), uint32(0), uint32(4096))

	f.Fuzz(func(t *testing.T, hashPrefix bool, blockKB uint16, id uint64, size, offset, length uint32) {
		bkb := int(blockKB%16384) + 64 // 64 KiB .. 16 MiB
		size %= 64 << 20
		if length == 0 || offset > size || length > size-offset {
			return
		}
		format := meta.Format{
			Name:       "fuzzvol",
			BlockSize:  bkb,
			HashPrefix: hashPrefix,
		}
		bsize := uint32(bkb * 1024)

		securitytest.Run(t, vfsKnownIssues, func() {
			objs := CalcObjects(format, id, size, offset, length)
			var total uint64
			for _, o := range objs {
				if id != 0 && (o.Size == 0 || o.Size > bsize || o.Off >= o.Size || o.Len > o.Size-o.Off) {
					securitytest.Violatef("invalid object range %+v for blockSize=%d", o, bsize)
				}
				total += uint64(o.Len)
			}
			if total != uint64(length) {
				securitytest.Violatef("CalcObjects total length %d != slice length %d", total, length)
			}
		})
	})
}
