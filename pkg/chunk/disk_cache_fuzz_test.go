//go:build security

package chunk

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var diskCacheKnownIssues []securitytest.KnownIssue

// FuzzCacheKeyCanonicalPathConfined checks that any key parsed via getCacheKey
// and mapped back via getPathFromKey stays strictly inside cacheDir/stagingDir
// and round-trips deterministically.
func FuzzCacheKeyCanonicalPathConfined(f *testing.F) {
	for _, k := range []string{
		"chunks/0/0/1_0_4",
		"chunks/01/00/2_0_4096",
		"../outside/1_2_3",
		"chunks/../../etc/passwd",
		"",
		"///___",
	} {
		f.Add(k, false)
		f.Add(k, true)
	}
	root := filepath.Join(string(filepath.Separator), "jfscache")
	f.Fuzz(func(t *testing.T, rawKey string, hashPrefix bool) {
		securitytest.Run(t, diskCacheKnownIssues, func() {
			c := &diskCache{dir: root, hashPrefix: hashPrefix}
			ck := c.getCacheKey(rawKey)
			canonical := c.getPathFromKey(ck)
			if got := c.getCacheKey(canonical); got != ck {
				securitytest.Violatef("cacheKey round-trip mismatch for %q -> %q: got %+v, want %+v", rawKey, canonical, got, ck)
			}
			for base, p := range map[string]string{
				filepath.Join(root, cacheDir):   c.cachePath(canonical),
				filepath.Join(root, stagingDir): c.stagePath(canonical),
			} {
				if rel, err := filepath.Rel(base, p); err != nil || rel == "." || !filepath.IsLocal(rel) {
					securitytest.Violatef("canonical cache key %q mapped to %q outside %q", canonical, p, base)
				}
			}
		})
	})
}

func countOpenFDsForPath(tb testing.TB, target string) int {
	tb.Helper()
	if runtime.GOOS != "linux" {
		return 0
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		tb.Fatalf("read /proc/self/fd: %v", err)
	}
	deleted := target + " (deleted)"
	count := 0
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		if link == target || link == deleted {
			count++
		}
	}
	return count
}

// FuzzOpenAndReadCacheFile fuzzes disk cache file header/footer parsing and
// checksum-verified ReadAt across corrupted or attacker-planted cache files.
func FuzzOpenAndReadCacheFile(f *testing.F) {
	f.Add([]byte("hello world"), uint16(11), uint8(0), uint16(0), uint16(11))
	f.Add(make([]byte, 4096+8), uint16(4096), uint8(1), uint16(0), uint16(4096))
	f.Add([]byte{0x46, 0x53, 0x00, 0x04, 0x81, 0xa4, 't', 'i'}, uint16(1), uint8(2), uint16(0), uint16(16))
	f.Add([]byte{}, uint16(1), uint8(3), uint16(10), uint16(32))

	levels := []string{CsNone, CsFull, CsShrink, CsExtend}
	dir := f.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}

	f.Fuzz(func(t *testing.T, content []byte, dataLen uint16, levelIdx uint8, readOff, readLen uint16) {
		if len(content) > 256<<10 {
			return
		}
		length := int(dataLen) + 1 // positive block length (1..65536)
		level := levels[int(levelIdx)%len(levels)]
		name := filepath.Join(dir, "cache_block")
		if err := os.WriteFile(name, content, 0600); err != nil {
			t.Fatalf("write cache file: %v", err)
		}

		securitytest.Run(t, diskCacheKnownIssues, func() {
			cf, err := openCacheFile(name, length, level)
			if err != nil {
				return
			}
			defer func() { _ = cf.Close() }()

			var footer stageFooter
			if err := footer.unmarshal(cf); err == nil {
				if footer.Tier > maxTierID {
					securitytest.Violatef("stageFooter.unmarshal accepted out-of-range Tier %d > %d", footer.Tier, maxTierID)
				}
			}

			// Constrain the read range to the declared logical block [0, length),
			// matching rSlice.ReadAt's caller contract in cached_store.go.
			off := int(readOff) % length
			bufSize := int(readLen)%(length-off) + 1
			buf := make([]byte, bufSize)
			_, _ = cf.ReadAt(buf, int64(off))
		})
		if leaked := countOpenFDsForPath(t, name); leaked > 0 {
			t.Fatalf("openCacheFile leaked %d FD(s) for %s", leaked, name)
		}
	})
}

func TestSecurityCacheFileCorruptHeaders(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content []byte
		length  int
		level   string
	}{
		{"truncated", []byte("short"), 4096, CsFull},
		{"bad-footer-magic", append(make([]byte, 64), 0xde, 0xad, 0x00, 0x03, 1, 2, 3), 64, CsExtend},
		{"zero-footer-size", append(make([]byte, 64), 0x46, 0x53, 0x00, 0x00, 1), 64, CsShrink},
		{"corrupt-checksum", append([]byte("payload"), 0xff, 0xff, 0xff, 0xff), 7, CsFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name)
			if err := os.WriteFile(p, tc.content, 0600); err != nil {
				t.Fatal(err)
			}
			securitytest.Run(t, diskCacheKnownIssues, func() {
				cf, err := openCacheFile(p, tc.length, tc.level)
				if err != nil {
					return
				}
				defer cf.Close()
				var footer stageFooter
				_ = footer.unmarshal(cf)
				buf := make([]byte, tc.length)
				if tc.name == "corrupt-checksum" {
					if _, err := cf.ReadAt(buf, 0); err == nil {
						securitytest.Violatef("ReadAt succeeded on cache block with corrupted CRC32C")
					}
				}
			})
		})
	}
}
