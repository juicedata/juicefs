//go:build security

package meta

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var changelogKnownIssues []securitytest.KnownIssue

func newMemTestReplayer(tb testing.TB) (*Replayer, *baseMeta) {
	tb.Helper()
	dir := tb.TempDir()
	srcURI := "sqlite3://" + filepath.Join(dir, "src.db")
	dstURI := "sqlite3://" + filepath.Join(dir, "dst.db")
	for _, uri := range []string{srcURI, dstURI} {
		m := NewClient(uri, DefaultConf())
		if err := m.Init(&Format{
			Name:           "sec-replay",
			UUID:           "sec-replay-uuid",
			Storage:        "mem",
			Bucket:         "sec",
			BlockSize:      4096,
			DirStats:       true,
			UserGroupQuota: true,
		}, true); err != nil {
			tb.Fatalf("init %s: %s", uri, err)
		}
		_ = m.Shutdown()
	}
	src := NewClient(srcURI, DefaultConf())
	if _, err := src.Load(true); err != nil {
		tb.Fatalf("load src: %s", err)
	}
	r, err := NewReplayer(dstURI, src, false)
	if err != nil {
		_ = src.Shutdown()
		tb.Fatalf("new replayer: %s", err)
	}
	r.progressLog, err = os.Create(filepath.Join(dir, "progress.log"))
	if err != nil {
		_ = r.Close()
		_ = src.Shutdown()
		tb.Fatalf("create progress log: %s", err)
	}
	tb.Cleanup(func() {
		_ = r.Close()
		_ = src.Shutdown()
	})
	return r, r.dst.getBase()
}

// FuzzChangelogParseAndReplay fuzzes ParseChangeEntry, Validate, and Replay
// across arbitrary untrusted changelog lines, checking for absence of panics
// and bounded per-entry memory allocation.
func FuzzChangelogParseAndReplay(f *testing.F) {
	seeds := []string{
		"1.0|CREATE(1,file.txt,1000,1000,1,420,18,,Keep,true,0,420):5000|(3,1)",
		"1.1|SETATTR(5000,127,1,420,1000,1000,10,10,10,10,10,10,4096,0,0)|(3,2)",
		"1.2|TRUNCATE(5000,0,8192,0)|(3,3)",
		"1.3|FALLOCATE(5000,0,0,4096)|(3,4)",
		"1.4|COMPACTCHUNK(5000,0,0,0,100,0,4096)|(3,5)",
		"1.5|SETXATTR(5000,user.k,val,0)|(3,6)",
		"1.6|UNLINKBATCH(1,file.txt,0,true):5000,false|(3,7)",
		"1.7|SETQUOTA(1,1000,1048576,100,-1,-1)|(3,8)",
		"bad-line",
		"1.0|COMPACTCHUNK(5000,0,0,0,100,0,4096,extra)|(3,9)",
	}
	for _, s := range seeds {
		f.Add(int64(1), s)
	}

	r, _ := newMemTestReplayer(f)

	f.Fuzz(func(t *testing.T, ver int64, line string) {
		if len(line) > 32<<10 {
			return
		}
		if ver <= 0 {
			ver = 1
		}
		securitytest.Run(t, changelogKnownIssues, func() {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)

			e, err := ParseChangeEntry(ver, line)
			if err == nil {
				if err := e.Validate(); err == nil {
					_ = r.Replay(Background(), e)
				}
			}

			runtime.ReadMemStats(&after)
			if grow := after.TotalAlloc - before.TotalAlloc; grow > (64<<20)+64*uint64(len(line)) {
				securitytest.Violatef("unbounded allocation during changelog parse/replay: %d MiB for %d-byte entry",
					grow>>20, len(line))
			}
		})
	})
}

func TestSecurityChangelogBounds(t *testing.T) {
	r, dst := newMemTestReplayer(t)
	var ino Ino
	var attr Attr
	if st := dst.Create(Background(), RootInode, "target", 0644, 0, 0, &ino, &attr); st != 0 {
		t.Fatalf("create target: %s", st)
	}

	malicious := []struct {
		name string
		body string
	}{
		{
			name: "huge-compactchunk-slice-count",
			body: fmt.Sprintf("COMPACTCHUNK(%d,0,0,1073741824,100,0,4096)", ino),
		},
		{
			name: "overflow-truncate-length",
			body: fmt.Sprintf("TRUNCATE(%d,0,18446744073709551615,0)", ino),
		},
		{
			name: "overflow-fallocate-size",
			body: fmt.Sprintf("FALLOCATE(%d,0,18446744073709551000,4096)", ino),
		},
		{
			name: "invalid-setattr-mode-overflow",
			body: fmt.Sprintf("SETATTR(%d,127,0,0,0,999999,0,1,0,1,0,1,0,0,0)", ino),
		},
		{
			name: "invalid-create-mode-overflow",
			body: "CREATE(1,evil,0,0,1,999999,0,,Keep,true,0,999999):9000",
		},
	}

	for _, tc := range malicious {
		t.Run(tc.name, func(t *testing.T) {
			securitytest.Run(t, changelogKnownIssues, func() {
				e, err := ParseChangeEntry(10, "2.0|"+tc.body+"|(3,10)")
				if err != nil {
					return
				}
				if err := r.Replay(Background(), e); err == nil {
					securitytest.Violatef("malicious changelog entry %s (%s) unexpectedly succeeded", tc.name, tc.body)
				}
			})
		})
	}
}
