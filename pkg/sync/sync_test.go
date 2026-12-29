/*
 * JuiceFS, Copyright 2018 Juicedata, Inc.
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
package sync

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juju/ratelimit"
)

func collectAll(c <-chan object.Object) []string {
	r := make([]string, 0)
	for s := range c {
		r = append(r, s.Key())
	}
	return r
}

// nolint:errcheck
func TestIterator(t *testing.T) {
	m, _ := object.CreateStorage("mem", "", "", "", "")
	m.Put(ctx, "a", bytes.NewReader([]byte("a")))
	m.Put(ctx, "b", bytes.NewReader([]byte("a")))
	m.Put(ctx, "aa", bytes.NewReader([]byte("a")))
	m.Put(ctx, "c", bytes.NewReader([]byte("a")))

	ch, _ := ListAll(m, "", "a", "b", true)
	keys := collectAll(ch)
	if len(keys) != 3 {
		t.Fatalf("length should be 3, but got %d", len(keys))
	}
	if !reflect.DeepEqual(keys, []string{"a", "aa", "b"}) {
		t.Fatalf("result wrong: %s", keys)
	}

	// Single object
	s, _ := object.CreateStorage("mem", "", "", "", "")
	s.Put(ctx, "a", bytes.NewReader([]byte("a")))
	ch, _ = ListAll(s, "", "", "", true)
	keys = collectAll(ch)
	if !reflect.DeepEqual(keys, []string{"a"}) {
		t.Fatalf("result wrong: %s", keys)
	}
}

func TestIeratorSingleEmptyKey(t *testing.T) {
	// utils.SetLogLevel(logrus.DebugLevel)

	// Construct mem storage
	s, _ := object.CreateStorage("mem", "", "", "", "")
	err := s.Put(ctx, "abc", bytes.NewReader([]byte("abc")))
	if err != nil {
		t.Fatalf("Put error: %q", err)
	}

	// Simulate command line prefix in SRC or DST
	s = object.WithPrefix(s, "abc")
	ch, _ := ListAll(s, "", "", "", true)
	keys := collectAll(ch)
	if !reflect.DeepEqual(keys, []string{""}) {
		t.Fatalf("result wrong: %s", keys)
	}
}

func deepEqualWithOutMtime(a, b object.Object) bool {
	return a.IsDir() == b.IsDir() && a.Key() == b.Key() && a.Size() == b.Size() &&
		math.Abs(a.Mtime().Sub(b.Mtime()).Seconds()) < 1
}

// nolint:errcheck
func TestSync(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"
	config := &Config{
		Start:       "",
		End:         "",
		Threads:     50,
		ListThreads: 1,
		Update:      true,
		Perms:       true,
		Dry:         false,
		DeleteSrc:   false,
		Limit:       -1,
		DeleteDst:   false,
		Exclude:     []string{"c*"},
		Include:     []string{"a[1-9]", "a*"},
		MaxSize:     math.MaxInt64,
		Verbose:     false,
		Quiet:       true,
	}
	os.Args = []string{"--include", "a[1-9]", "--exclude", "a*", "--exclude", "c*"}
	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	a.Put(ctx, "a1", bytes.NewReader([]byte("a1")))
	a.Put(ctx, "a2", bytes.NewReader([]byte("a2")))
	a.Put(ctx, "abc", bytes.NewReader([]byte("abc")))
	a.Put(ctx, "c1", bytes.NewReader([]byte("c1")))
	a.Put(ctx, "c2", bytes.NewReader([]byte("c2")))

	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	b.Put(ctx, "a1", bytes.NewReader([]byte("a1")))
	b.Put(ctx, "ba", bytes.NewReader([]byte("a1")))

	// Copy a2
	if err := Sync(ctx, a, b, config); err != nil {
		t.Fatalf("sync: %s", err)
	}
	if c := copied.Current(); c != 1 {
		t.Fatalf("should copy 1 keys, but got %d", c)
	}

	if err := Sync(ctx, a, b, config); err != nil {
		t.Fatalf("sync: %s", err)
	}
	// No copy occurred
	if c := copied.Current(); c != 0 {
		t.Fatalf("should copy 0 keys, but got %d", c)
	}

	// Now a: {"a1", "a2", "abc", "c1", "c2"}, b: {"a1", "a2", "ba"}
	// Copy "ba" from b to a
	os.Args = []string{}
	config.Exclude = nil
	config.rules = nil
	if err := Sync(ctx, b, a, config); err != nil {
		t.Fatalf("sync: %s", err)
	}
	if c := copied.Current(); c != 1 {
		t.Fatalf("should copy 1 keys, but got %d", c)
	}
	// Now a: {"a1", "a2", "abc", "ba", "c1", "c2"}, b: {"a1", "a2", "ba"}
	aRes, _ := ListAll(a, "", "", "", true)
	bRes, _ := ListAll(b, "", "", "", true)

	var aObjs, bObjs []object.Object
	for obj := range aRes {
		aObjs = append(aObjs, obj)
	}
	for obj := range bRes {
		bObjs = append(bObjs, obj)
	}

	if !deepEqualWithOutMtime(aObjs[1], bObjs[1]) {
		t.FailNow()
	}

	if !deepEqualWithOutMtime(aObjs[4], bObjs[len(bObjs)-1]) {
		t.Fatalf("expect %+v but got %+v", aObjs[4], bObjs[len(bObjs)-1])
	}
	// Test --force-update option
	config.ForceUpdate = true
	// Forcibly copy {"a1", "a2", "abc","c1","c2","ba"} from a to b.
	if err := Sync(ctx, a, b, config); err != nil {
		t.Fatalf("sync: %s", err)
	}
}

// Regression test for https://github.com/juicedata/juicefs/issues/7216.
// --force-update may skip listing the destination only when --delete-dst does
// not need that listing to find extraneous objects.
func TestSyncForceUpdateDeleteDst(t *testing.T) {
	testCases := []struct {
		name        string
		listThreads int
		listDepth   int
	}{
		{name: "single listing thread", listThreads: 1, listDepth: 1},
		{name: "parallel listing", listThreads: 2, listDepth: 2},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")

			if err := src.Put(ctx, "shared/file", bytes.NewReader([]byte("new"))); err != nil {
				t.Fatalf("put src shared/file: %s", err)
			}
			if err := src.Put(ctx, "src-only/file", bytes.NewReader([]byte("source"))); err != nil {
				t.Fatalf("put src src-only/file: %s", err)
			}
			if err := dst.Put(ctx, "shared/file", bytes.NewReader([]byte("old"))); err != nil {
				t.Fatalf("put dst shared/file: %s", err)
			}
			if err := dst.Put(ctx, "dst-only/file", bytes.NewReader([]byte("extra"))); err != nil {
				t.Fatalf("put dst dst-only/file: %s", err)
			}

			if err := Sync(ctx, src, dst, &Config{
				Threads:     4,
				ListThreads: testCase.listThreads,
				ListDepth:   testCase.listDepth,
				ForceUpdate: true,
				DeleteDst:   true,
				Quiet:       true,
				Limit:       -1,
				MaxSize:     math.MaxInt64,
			}); err != nil {
				t.Fatalf("sync: %s", err)
			}

			reader, err := dst.Get(ctx, "shared/file", 0, -1)
			if err != nil {
				t.Fatalf("get dst shared/file: %s", err)
			}
			content, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("read dst shared/file: %s", err)
			}
			if string(content) != "new" {
				t.Fatalf("shared/file content = %q, want %q", content, "new")
			}
			if _, err := dst.Head(ctx, "src-only/file"); err != nil {
				t.Fatalf("head dst src-only/file: %s", err)
			}
			if _, err := dst.Head(ctx, "dst-only/file"); !os.IsNotExist(err) {
				t.Fatalf("head dst dst-only/file: %v, want not exist", err)
			}
		})
	}
}

// Directories listed as child prefixes must be synced even when --start
// sorts before them, regardless of the number of list threads.
func TestSyncDirsWithStartAndListThreads(t *testing.T) {
	for _, listThreads := range []int{1, 2} {
		t.Run(fmt.Sprintf("list-threads=%d", listThreads), func(t *testing.T) {
			tmpSrc := t.TempDir() + "/"
			tmpDst := t.TempDir() + "/"
			src, _ := object.CreateStorage("file", tmpSrc, "", "", "")
			dst, _ := object.CreateStorage("file", tmpDst, "", "", "")
			for _, key := range []string{"a", "p/", "q/x"} {
				if err := src.Put(ctx, key, bytes.NewReader([]byte(key))); err != nil {
					t.Fatalf("put src %s: %s", key, err)
				}
			}
			if err := os.Chmod(tmpSrc+"q", 0700); err != nil {
				t.Fatalf("chmod src q: %s", err)
			}
			config := &Config{
				Start:       "a",
				Threads:     10,
				ListThreads: listThreads,
				ListDepth:   1,
				Dirs:        true,
				Perms:       true,
				Limit:       -1,
				MaxSize:     math.MaxInt64,
				Quiet:       true,
			}
			if err := Sync(ctx, src, dst, config); err != nil {
				t.Fatalf("sync: %s", err)
			}
			if fi, err := os.Stat(tmpDst + "p"); err != nil || !fi.IsDir() {
				t.Fatalf("empty dir p should be synced: %v", err)
			}
			if fi, err := os.Stat(tmpDst + "q"); err != nil {
				t.Fatalf("stat dst q: %s", err)
			} else if fi.Mode().Perm() != 0700 {
				t.Fatalf("mode of dir q should be synced: got %o, want 700", fi.Mode().Perm())
			}
		})
	}
}

func TestSyncKeyRange(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "0", "a", "aa", "b", "c", "d/sub/a", "d/sub/b", "d/sub/c", "z")
	for _, threads := range []int{1, 2} {
		for _, sorted := range []bool{false, true} {
			t.Run(fmt.Sprintf("threads=%d/sorted=%t", threads, sorted), func(t *testing.T) {
				cfg := &Config{
					Threads: 1, ListThreads: threads, ListDepth: 2,
					Limit: -1, MaxSize: math.MaxInt64, Quiet: true, DeleteDst: true,
				}
				if sorted {
					cfg.ExternalSortDir = t.TempDir()
				}
				for _, tc := range []struct {
					start, end string
					want       []string
				}{
					{"a", "b", []string{"1", "a", "aa", "b", "y"}},
					{"b", "b", []string{"1", "ab", "b", "y"}},
					{"aa0", "bb", []string{"1", "b", "y"}},
					{"a/nonexistent", "b", []string{"1", "aa", "b", "y"}},
					{"d/sub/b", "d/sub/c", []string{"1", "ab", "d/sub/b", "d/sub/c", "y"}},
				} {
					dir := t.TempDir()
					dst, _ := object.CreateStorage("file", dir+"/", "", "", "")
					putObjects(t, dst, "1", "ab", "y")
					cfg.Start, cfg.End = tc.start, tc.end
					if err := Sync(ctx, src, dst, cfg); err != nil {
						t.Fatal(err)
					}
					var got []string
					err := fs.WalkDir(os.DirFS(dir), ".", func(key string, d fs.DirEntry, err error) error {
						if err == nil && !d.IsDir() {
							got = append(got, key)
						}
						return err
					})
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, tc.want) {
						t.Errorf("[%q, %q]: got %q, want %q", tc.start, tc.end, got, tc.want)
					}
				}
			})
		}
	}
}

func TestSyncKeyRangePathAliases(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	for alias, key := range map[string]string{"./a": "a", "dir//a": "dir/a"} {
		t.Run(alias, func(t *testing.T) {
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, dst, key)
			cfg := newTestConfig()
			cfg.Start, cfg.End, cfg.ListThreads = alias, alias, 1
			cfg.DeleteDst, cfg.EnableCheckpoint = true, false
			if err := Sync(ctx, src, dst, cfg); err != nil {
				t.Fatal(err)
			}
			assertDstHasKeys(t, dst, key)
		})
	}
}

func TestListRangeResume(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "dir/a", "dir/b", "dir/c")
	for _, tc := range []struct {
		start, end   string
		includeStart bool
		want         []string
	}{
		{"dir", "dir/", true, []string{"dir/"}},
		{"dir/", "dir/", false, nil},
		{"dir/", "dir/a", true, []string{"dir/", "dir/a"}},
		{"dir/a", "dir/b", true, []string{"dir/a", "dir/b"}},
		{"dir/a", "dir/b", false, []string{"dir/b"}},
	} {
		for _, prefix := range []string{"", "dir/"} {
			ch, err := listAll(ctx, src, prefix, tc.start, tc.end, true, tc.includeStart, "")
			if err != nil {
				t.Fatal(err)
			}
			if got := collectKeys(t, ch); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("prefix=%q start=%q end=%q includeStart=%t: got %q, want %q", prefix, tc.start, tc.end, tc.includeStart, got, tc.want)
			}
		}
	}
}

func TestSyncKeyRangeEndDirectory(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "dir/file")
	denied := &permDenyListStore{ObjectStorage: src, deny: map[string]error{"dir/": os.ErrPermission}}
	for _, threads := range []int{1, 2} {
		t.Run(fmt.Sprintf("threads=%d", threads), func(t *testing.T) {
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			cfg := &Config{
				Start: "a", End: "dir/", Dirs: true, DeleteDst: true,
				Threads: 1, ListThreads: threads, ListDepth: 2, Limit: -1, MaxSize: math.MaxInt64, Quiet: true,
			}
			if err := Sync(ctx, denied, dst, cfg); err != nil {
				t.Fatal(err)
			}
			assertDstHasKeys(t, dst, "dir/")
		})
	}
}

type boundedEndStore struct{ object.ObjectStorage }

func (s boundedEndStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if delimiter != "/" || (prefix != "" && prefix != "dir/") {
		return nil, false, "", fmt.Errorf("listed excluded children under %q", prefix)
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestSyncKeyRangeUnorderedEndDirectory(t *testing.T) {
	store := boundedEndStore{newUnorderedStore(t, []string{"dir/", "dir/a", "dir/b", "dir/c", "dir/nested/file"})}
	ch, err := listAll(ctx, store, "dir/", "a", "dir/", true, true, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := collectKeys(t, ch); !reflect.DeepEqual(got, []string{"dir/"}) {
		t.Fatalf("endpoint listing = %q", got)
	}
	dst, _ := object.CreateStorage("mem", "destination", "", "", "")
	putObjects(t, dst, "dir/")
	cfg := newTestConfig()
	cfg.Start, cfg.End = "a", "dir/"
	cfg.Dirs, cfg.DeleteDst, cfg.EnableCheckpoint = true, true, false
	cfg.ExternalSortDir = t.TempDir()
	if err := Sync(ctx, store, dst, cfg); err != nil {
		t.Fatal(err)
	}
	assertDstHasKeys(t, dst, "dir/")
}

func TestSyncKeyRangeSyntheticDirectory(t *testing.T) {
	src, _ := object.CreateStorage("mem", "synthetic", "", "", "")
	dst, _ := object.CreateStorage("mem", "marker", "", "", "")
	putObjects(t, src, "dir/file")
	putObjects(t, dst, "dir/")
	cfg := newTestConfig()
	cfg.Start, cfg.End, cfg.Dirs = "dir/", "dir/", true
	cfg.ForceUpdate = true
	cfg.ListThreads, cfg.EnableCheckpoint = 1, false
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	marker, err := dst.Head(ctx, "dir/")
	if err != nil || marker.Size() != int64(len("dir/")) {
		t.Fatalf("destination marker = %+v, %v", marker, err)
	}
}

type finalMarkerStore struct {
	object.ObjectStorage
	more bool
}

func (s finalMarkerStore) List(_ context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	return []object.Object{&obj{key: "dir"}}, s.more, "", nil
}

func TestSyncKeyRangeMarkerEOF(t *testing.T) {
	base, _ := object.CreateStorage("mem", "marker", "", "", "")
	if _, err := findDirInParent(ctx, finalMarkerStore{base, false}, "dir/", true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("parent lookup = %v, want absent", err)
	}
}

func TestSyncKeyRangeFlatMarkerStall(t *testing.T) {
	base, _ := object.CreateStorage("mem", "marker", "", "", "")
	for _, end := range []string{"dir", "z", ""} {
		ch, err := listAll(ctx, finalMarkerStore{base, true}, "", "", end, true, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if first, err := nextObj(ctx, ch); err != nil || first == nil || first.Key() != "dir" {
			t.Fatalf("first entry = %v, %v", first, err)
		}
		_, err = nextObj(ctx, ch)
		if (end == "dir" && err != nil) || (end != "dir" && !errors.Is(err, errListFailed)) {
			t.Errorf("end %q: %v", end, err)
		}
	}
	dst, _ := object.CreateStorage("mem", "dst", "", "", "")
	putObjects(t, base, "dir")
	putObjects(t, dst, "dir", "later")
	cfg := newTestConfig()
	cfg.End, cfg.ListThreads, cfg.DeleteDst, cfg.EnableCheckpoint = "z", 1, true, false
	if err := Sync(ctx, finalMarkerStore{base, true}, dst, cfg); !errors.Is(err, errListFailed) {
		t.Fatalf("stalled sync: %v", err)
	}
	assertDstHasKeys(t, dst, "later")
}

type flatListPage struct {
	keys []string
	more bool
	next string
}

type flatPageStore struct {
	object.ObjectStorage
	pages []flatListPage
}

func (s *flatPageStore) List(_ context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if len(s.pages) == 0 {
		// EOF makes an unexpected retry observable without hanging the test.
		return nil, false, "", nil
	}
	page := s.pages[0]
	s.pages = s.pages[1:]
	var objs []object.Object
	for _, key := range page.keys {
		// Azure applies the marker to the contents of each service page.
		if key > marker {
			objs = append(objs, &obj{key: key})
		}
	}
	return objs, page.more, page.next, nil
}

func TestSyncKeyRangeFlatEmptyPageBound(t *testing.T) {
	base, _ := object.CreateStorage("mem", "flat", "", "", "")
	store := &flatPageStore{base, []flatListPage{
		{[]string{"a"}, true, "next"},
		{[]string{"b", "z"}, false, ""},
	}}
	ch, err := listAll(t.Context(), store, "", "m", "z", false, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := collectKeys(t, ch); !reflect.DeepEqual(got, []string{"z"}) {
		t.Fatalf("keys after m = %q, want [z]", got)
	}
}

func TestSyncKeyRangeFlatEmptyPageStall(t *testing.T) {
	base, _ := object.CreateStorage("mem", "flat", "", "", "")
	for name, pages := range map[string][]flatListPage{
		"first":     {{more: true}},
		"unchanged": {{more: true, next: "next"}, {more: true, next: "next"}},
		"empty":     {{more: true, next: "next"}, {more: true}},
	} {
		t.Run(name, func(t *testing.T) {
			ch, err := listAll(t.Context(), &flatPageStore{base, pages}, "", "m", "z", false, false, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := nextObj(t.Context(), ch); !errors.Is(err, errListFailed) {
				t.Fatalf("empty stalled page = %v, want listing failure", err)
			}
		})
	}
}

func TestSyncKeyRangePermissionChain(t *testing.T) {
	base, _ := object.CreateStorage("mem", "denied", "", "", "")
	store := rangeLinkStore{ObjectStorage: base, listErr: os.ErrPermission, headErr: os.ErrPermission}
	if _, err := startObject(ctx, store, "dir/", true, false); !errors.Is(err, os.ErrPermission) {
		t.Errorf("start lookup: %v", err)
	}
	if _, err := listStartLink(ctx, store, "link"); !errors.Is(err, os.ErrPermission) {
		t.Errorf("link lookup: %v", err)
	}
	dst, _ := object.CreateStorage("mem", "dst", "", "", "")
	putObjects(t, dst, "dir/file")
	cfg := newTestConfig()
	cfg.Start, cfg.End, cfg.ListThreads = "dir/", "z", 1
	cfg.DeleteDst, cfg.EnableCheckpoint = true, false
	if err := Sync(ctx, store, dst, cfg); err == nil || !skipDeleteDst.Load() {
		t.Fatalf("source permission error did not suppress deletes: %v", err)
	}
	assertDstHasKeys(t, dst, "dir/file")
}

type streamStartStore struct {
	object.ObjectStorage
	first   object.Object
	drained chan struct{}
}

func (s streamStartStore) List(context.Context, string, string, string, string, int64, bool) ([]object.Object, bool, string, error) {
	return nil, false, "", utils.ErrNotSUP
}

func (s streamStartStore) Head(context.Context, string) (object.Object, error) {
	return nil, os.ErrPermission
}

func (s streamStartStore) ListAll(ctx context.Context, prefix, marker string, follow bool) (<-chan object.Object, error) {
	ch := make(chan object.Object, 1)
	ch <- s.first
	go func() {
		defer close(s.drained)
		defer close(ch)
		<-ctx.Done()
		ch <- &obj{key: prefix + "1"}
		ch <- &obj{key: prefix + "2"}
	}()
	return ch, nil
}

func TestSyncKeyRangeListAllStart(t *testing.T) {
	for _, first := range []object.Object{&obj{key: "a"}, &obj{key: "aa"}, nil} {
		store := streamStartStore{first: first, drained: make(chan struct{})}
		got, err := startObject(t.Context(), store, "a", true, false)
		if first == nil {
			if !errors.Is(err, errListFailed) {
				t.Fatalf("listing sentinel: %v", err)
			}
		} else if err != nil || (first.Key() == "a" && got != first) || (first.Key() != "a" && got != nil) {
			t.Fatalf("first %v: got %v, %v", first, got, err)
		}
		select {
		case <-store.drained:
		case <-time.After(3 * time.Second):
			t.Fatal("probe did not cancel and drain ListAll")
		}
	}
}

type rangeErrorStore struct {
	object.ObjectStorage
	headErr, pageErr error
}

func (s rangeErrorStore) Head(ctx context.Context, key string) (object.Object, error) {
	if key == "a" && s.headErr != nil {
		return nil, s.headErr
	}
	return s.ObjectStorage.Head(ctx, key)
}

func (s rangeErrorStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if delimiter != "/" || s.headErr != nil {
		return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
	}
	if token == "" {
		return nil, true, "next", nil
	}
	return nil, true, token, s.pageErr
}

func TestSyncKeyRangeErrors(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "a", "b")
	for name, store := range map[string]rangeErrorStore{
		"head":          {src, errors.New("temporary head failure"), nil},
		"permission":    {src, os.ErrPermission, nil},
		"second page":   {src, nil, errors.New("list failed")},
		"stalled token": {src, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, dst, "a", "b")
			cfg := &Config{Start: "a", End: "c", DeleteDst: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
			listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			err := Sync(listCtx, store, dst, cfg)
			// Head is not authoritative: listing still returns the start key.
			// A failed page must still abort before destination deletion.
			if name == "head" || name == "permission" {
				if err != nil || listCtx.Err() != nil {
					t.Fatalf("listing should satisfy an inclusive start without Head, got %v", err)
				}
			} else if err == nil || listCtx.Err() != nil {
				t.Fatalf("expected a listing error, got %v", err)
			}
			assertDstHasKeys(t, dst, "a", "b")
		})
	}
}

type denyHeadStore struct {
	object.ObjectStorage
	heads atomic.Int32
}

func (s *denyHeadStore) Head(context.Context, string) (object.Object, error) {
	s.heads.Add(1)
	return nil, errors.New("403 Forbidden")
}

func TestSyncKeyRangeListWithoutHead(t *testing.T) {
	for _, threads := range []int{1, 2} {
		t.Run(fmt.Sprintf("listThreads=%d", threads), func(t *testing.T) {
			src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			dstBase, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, src, "a", "b")
			putObjects(t, dstBase, "a", "b")
			dst := &denyHeadStore{ObjectStorage: dstBase}
			cfg := newTestConfig()
			cfg.Start, cfg.End = "a", "b"
			cfg.Threads, cfg.ListThreads, cfg.ListDepth = 1, threads, 1
			cfg.Dry = true
			cfg.EnableCheckpoint = false
			if err := Sync(ctx, src, dst, cfg); err != nil {
				t.Fatal(err)
			}
			if dst.heads.Load() != 0 {
				t.Fatalf("listing called Head %d times", dst.heads.Load())
			}
		})
	}
}

type slowPrefixCopyStore struct {
	object.ObjectStorage
	started, listingFailed chan struct{}
}

func (s slowPrefixCopyStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if prefix == "bad/" && delimiter == "/" {
		select {
		case <-s.started:
		case <-ctx.Done():
			return nil, false, "", ctx.Err()
		}
		close(s.listingFailed)
		return nil, false, "", errors.New("bad prefix")
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func (s slowPrefixCopyStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	if key == "good/a" {
		close(s.started)
		<-s.listingFailed
		// Keep the single worker busy while the producer closes the task queue.
		time.Sleep(100 * time.Millisecond)
	}
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

func TestSyncKeyRangeDrainAfterListingFailure(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(fmt.Sprintf("remote=%t", remote), func(t *testing.T) { testDrainAfterListingFailure(t, remote) })
	}
}

func testDrainAfterListingFailure(t *testing.T, remote bool) {
	src, _ := object.CreateStorage("mem", "src", "", "", "")
	dst, _ := object.CreateStorage("mem", "dst", "", "", "")
	putObjects(t, src, "good/a", "good/b", "good/c", "bad/x")
	putObjects(t, dst, "extra/")
	dstDelayDelMu.Lock()
	saved := dstDelayDel
	dstDelayDel = nil
	dstDelayDelMu.Unlock()
	t.Cleanup(func() { dstDelayDelMu.Lock(); dstDelayDel = saved; dstDelayDelMu.Unlock() })
	store := slowPrefixCopyStore{src, make(chan struct{}), make(chan struct{})}
	cfg := newTestConfig()
	cfg.Threads, cfg.ListThreads, cfg.ListDepth = 1, 3, 2
	cfg.DeleteDst, cfg.Dirs = true, true
	if remote {
		if runtime.GOOS == "windows" {
			t.Skip("requires a POSIX shell")
		}
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/rsync", []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		cfg.Workers, cfg.ManagerAddr = []string{"worker"}, "127.0.0.1:0"
	}
	listCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := Sync(listCtx, store, dst, cfg); err == nil || !strings.Contains(err.Error(), "bad prefix") {
		t.Fatalf("sync: %v", err)
	}
	if listCtx.Err() != nil {
		t.Fatal("listing failure waited for the caller to cancel")
	}
	assertDstHasKeys(t, dst, "good/a", "good/b", "good/c", "extra/")
	ckpt, err := NewCheckpointManager(store, dst, cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ckpt.DstDelayDel, []string{"extra/"}) {
		t.Fatalf("checkpoint pending deletes = %q", ckpt.DstDelayDel)
	}
}

type stalledChildStore struct {
	object.ObjectStorage
}

func (s stalledChildStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if prefix == "dir/sub/" && delimiter == "/" {
		return nil, true, token, nil
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestSyncKeyRangeStalledChild(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "dir/sub/pending", "dir/sub/y")
	for _, mode := range []string{"parallel", "files-from", "resume", "non-dry"} {
		t.Run(mode, func(t *testing.T) {
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			cfg := newTestConfig()
			cfg.Start, cfg.End = "dir/a", "dir/z"
			cfg.ListDepth = 3
			cfg.EnableCheckpoint = mode == "resume"
			switch mode {
			case "files-from":
				cfg.FilesFrom = t.TempDir() + "/prefixes"
				if err := os.WriteFile(cfg.FilesFrom, []byte("dir/\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "resume":
				seedCheckpoint(t, src, dst, cfg)
			}
			cfg.Dry = mode != "non-dry"
			listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			err := Sync(listCtx, stalledChildStore{src}, dst, cfg)
			if err == nil || !strings.Contains(err.Error(), "dir/sub/") || !strings.Contains(err.Error(), "did not advance") {
				t.Fatalf("expected stalled child listing error, got %v", err)
			}
			if !cfg.Dry && failed.Current() != 1 {
				t.Fatalf("counted %d failures for one stalled child", failed.Current())
			}
		})
	}
}

// Expose the same capabilities as SFTP and reject any listing through the link.
// Checking the requested prefix also catches probes that return an empty page.
type noFollowListStore struct {
	object.ObjectStorage
	object.SupportSymlink
}

func (s noFollowListStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if !follow && strings.HasPrefix(prefix, "alias/") {
		return nil, false, "", fmt.Errorf("unexpected listing through link: %q", prefix)
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestSyncKeyRangeNoFollowAncestor(t *testing.T) {
	base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, base, "real/sub/file")
	src := noFollowListStore{base, base.(object.SupportSymlink)}
	if err := src.Symlink("real", "alias"); err != nil {
		t.Fatal(err)
	}
	for _, threads := range []int{1, 3} {
		t.Run(fmt.Sprintf("listThreads=%d", threads), func(t *testing.T) {
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, dst, "alias/sub/outside")
			cfg := newTestConfig()
			cfg.Start, cfg.End = "alias/sub/file", "alias/sub/file"
			cfg.Links, cfg.DeleteDst = true, true
			cfg.ListThreads, cfg.ListDepth = threads, 3
			if err := Sync(t.Context(), src, dst, cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := dst.Head(t.Context(), cfg.Start); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unexpected destination endpoint: %v", err)
			}
			assertDstHasKeys(t, dst, "alias/sub/outside")
		})
	}
}

func TestSyncKeyRangeLink(t *testing.T) {
	for _, target := range []string{"dir", "missing"} {
		t.Run(target, func(t *testing.T) {
			src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, src, "dir/file")
			if err := src.(object.SupportSymlink).Symlink(target, "link"); err != nil {
				t.Fatal(err)
			}
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, dst, "link")
			cfg := &Config{Start: "link", End: "link", Links: true, DeleteDst: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
			if err := Sync(ctx, src, dst, cfg); err != nil {
				t.Fatal(err)
			}
			if got, err := dst.(object.SupportSymlink).Readlink("link"); err != nil || got != target {
				t.Fatalf("link target = %q, want %q, err = %v", got, target, err)
			}
		})
	}
	t.Run("trailing slash", func(t *testing.T) {
		src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
		putObjects(t, src, "dir/file")
		if err := src.(object.SupportSymlink).Symlink("dir", "link"); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir() + "/"
		dst, _ := object.CreateStorage("file", dir, "", "", "")
		putObjects(t, dst, "link")
		cfg := &Config{Start: "link/", End: "link/", Links: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
		if err := Sync(ctx, src, dst, cfg); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dir + "link"); err != nil || string(got) != "link" {
			t.Fatalf("out-of-range file changed: %q, %v", got, err)
		}
	})
	t.Run("follow and filter", func(t *testing.T) {
		src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
		putObjects(t, src, "data")
		if err := src.(object.SupportSymlink).Symlink("data", "link"); err != nil {
			t.Fatal(err)
		}
		dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
		cfg := &Config{Start: "link", End: "link", MinSize: 1024, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
		if err := Sync(ctx, src, dst, cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := dst.Head(ctx, "link"); !os.IsNotExist(err) {
			t.Fatalf("expected small target to be excluded, got %v", err)
		}
	})
}

type rangeLinkStore struct {
	object.ObjectStorage
	object.SupportSymlink
	head     object.Object
	headErr  error
	listErr  error
	listLink bool
}

func (s rangeLinkStore) Head(context.Context, string) (object.Object, error) {
	return s.head, s.headErr
}

func (s rangeLinkStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if s.listErr != nil && (!s.listLink || followLink) {
		return nil, false, "", s.listErr
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, followLink)
}

func TestSyncKeyRangeLinkHead(t *testing.T) {
	src, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "data")
	sl := src.(object.SupportSymlink)
	if err := sl.Symlink("data", "link"); err != nil {
		t.Fatal(err)
	}
	t.Run("NFS target key", func(t *testing.T) {
		// Like NFS Head, return the target key and metadata with IsSymlink set.
		if err := sl.Symlink("data", "target"); err != nil {
			t.Fatal(err)
		}
		target, err := src.Head(ctx, "target")
		if err != nil {
			t.Fatal(err)
		}
		// List must not answer this probe. startObject has to consume Head,
		// which returns the target key with the link flag still set.
		store := rangeLinkStore{ObjectStorage: src, SupportSymlink: sl, head: target, listErr: utils.ErrNotSUP}
		obj, err := startObject(ctx, store, "link", true, false)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := obj.(object.File)
		if !ok || got.Key() != "link" || got.IsSymlink() || got.Size() != target.Size() || !got.Mtime().Equal(target.Mtime()) || needCopyPerms(got, target) {
			t.Fatalf("followed link = %+v, want key link with metadata of %+v", obj, target)
		}
	})
	t.Run("resolved directory", func(t *testing.T) {
		// JuiceFS resolves the last component before the trailing slash.
		putObjects(t, src, "dir/file")
		if err := sl.Symlink("dir", "alias"); err != nil {
			t.Fatal(err)
		}
		store := rangeLinkStore{ObjectStorage: src, SupportSymlink: sl, head: &obj{key: "alias/", isDir: true}}
		if got, err := startObject(ctx, store, "alias/", false, false); err != nil || got != nil {
			t.Fatalf("no-follow listing should omit alias/, got %+v, %v", got, err)
		}
	})
	t.Run("external link", func(t *testing.T) {
		store := rangeLinkStore{ObjectStorage: src, SupportSymlink: sl, headErr: utils.ErrExtlink, listErr: utils.ErrNotSUP, listLink: true}
		obj, err := startObject(ctx, store, "link", true, false)
		if err != nil || obj == nil || obj.Key() != "link" || !obj.IsSymlink() {
			t.Fatalf("expected unresolved link, got %+v, %v", obj, err)
		}
		if _, err := startObject(ctx, store, "data", true, false); err == nil {
			t.Fatal("expected Head error when Readlink fails")
		}
	})
}

type omitDirObjectStore struct {
	object.ObjectStorage
}

// List("dir/") returns children only, matching WebDAV.
func (s omitDirObjectStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if delimiter != "/" {
		return nil, false, "", utils.ErrNotSUP
	}
	if strings.HasSuffix(prefix, "/") && marker < prefix {
		marker = prefix
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestSyncWebDAVDirectoryStart(t *testing.T) {
	for _, threads := range []int{1, 2} {
		t.Run(fmt.Sprintf("list-threads=%d", threads), func(t *testing.T) {
			base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, base, "dir/file")
			src := omitDirObjectStore{base}
			dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			putObjects(t, dst, "dir/")
			cfg := &Config{
				Start: "a", End: "dir/", Dirs: true, DeleteDst: true,
				Threads: 1, ListThreads: threads, ListDepth: 2, Limit: -1, MaxSize: math.MaxInt64, Quiet: true,
			}
			if err := Sync(ctx, src, dst, cfg); err != nil {
				t.Fatal(err)
			}
			assertDstHasKeys(t, dst, "dir/")
		})
	}
}

func TestSyncKeyRangeWebDAVStartDirectory(t *testing.T) {
	base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	src := omitDirObjectStore{base}
	dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, src, "dir/")
	putObjects(t, dst, "dir/")
	cfg := newTestConfig()
	cfg.Start, cfg.ListThreads, cfg.ListDepth = "dir/", 2, 2
	cfg.Dirs, cfg.DeleteDst, cfg.EnableCheckpoint = true, true, false
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	assertDstHasKeys(t, dst, "dir/")
}

type continueKeyStore struct {
	object.ObjectStorage
	key string
}

func (s continueKeyStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if limit == 1 && prefix == s.key && delimiter == "/" {
		if token == "" {
			return nil, true, "more", nil
		}
		if token == "more" {
			obj, err := s.ObjectStorage.Head(ctx, s.key)
			if err != nil {
				return nil, false, "", err
			}
			return []object.Object{obj}, false, "", nil
		}
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestSyncStartKeyOnLaterPage(t *testing.T) {
	base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, base, "a")
	src := continueKeyStore{base, "a"}
	dir := t.TempDir()
	dst, _ := object.CreateStorage("file", dir+"/", "", "", "")
	putObjects(t, dst, "a")
	cfg := &Config{Start: "a", End: "a", DeleteDst: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/a"); err != nil {
		t.Fatalf("start key on a later page was treated as missing: %v", err)
	}
}

type flatStartStore struct {
	object.ObjectStorage
	heads atomic.Int32
	key   string
}

func (s *flatStartStore) Head(context.Context, string) (object.Object, error) {
	s.heads.Add(1)
	return nil, errors.New("403 Forbidden")
}

func (s *flatStartStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if delimiter != "" {
		return nil, false, "", utils.ErrNotSUP
	}
	if s.key < marker || (prefix != "" && !strings.HasPrefix(s.key, prefix)) {
		return nil, false, "", nil
	}
	obj, err := s.ObjectStorage.Head(ctx, s.key)
	if err != nil {
		return nil, false, "", err
	}
	return []object.Object{obj}, false, "", nil
}

func TestSyncFlatListStartWithoutHead(t *testing.T) {
	base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, base, "a")
	dstBase, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, dstBase, "a")
	src := &flatStartStore{ObjectStorage: base, key: "a"}
	dst := &flatStartStore{ObjectStorage: dstBase, key: "a"}
	cfg := &Config{Start: "a", End: "a", DeleteDst: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	if n := src.heads.Load() + dst.heads.Load(); n != 0 {
		t.Fatalf("flat listing fell back to Head %d times", n)
	}
	assertDstHasKeys(t, dstBase, "a")
}

type listCounter struct {
	object.ObjectStorage
	lists  atomic.Int32
	unwrap bool
}

func (c *listCounter) Unwrap() object.ObjectStorage {
	if !c.unwrap {
		return nil
	}
	return c.ObjectStorage
}

func (c *listCounter) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	c.lists.Add(1)
	return c.ObjectStorage.List(ctx, prefix, marker, token, delimiter, limit, follow)
}

func TestStartKeyExactLookupSkipsDirectoryScan(t *testing.T) {
	dir := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", dir, "", "", "")
	putObjects(t, src, "keep")
	for i := 0; i < 30; i++ {
		if err := os.WriteFile(fmt.Sprintf("%sother-%02d", dir, i), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	wrapped := &listCounter{ObjectStorage: src, unwrap: true}
	obj, err := startObject(ctx, wrapped, "keep", true, false)
	if err != nil || obj == nil || obj.Key() != "keep" {
		t.Fatalf("lookup keep: %+v %v", obj, err)
	}
	if wrapped.lists.Load() != 0 {
		t.Fatalf("filesystem start lookup listed the directory %d times", wrapped.lists.Load())
	}
	if obj, err := startObject(ctx, wrapped, "missing", true, false); err != nil || obj != nil {
		t.Fatalf("missing key: %+v %v", obj, err)
	}
	if wrapped.lists.Load() != 0 {
		t.Fatalf("missing filesystem key listed the directory %d times", wrapped.lists.Load())
	}
	plain := &listCounter{ObjectStorage: src}
	if obj, err := startObject(ctx, plain, "keep", true, false); err != nil || obj == nil || obj.Key() != "keep" {
		t.Fatalf("list-only lookup: %+v %v", obj, err)
	}
	if plain.lists.Load() == 0 {
		t.Fatal("list-only store did not use listing")
	}
}

func TestSyncDanglingLinkKeepsLargerDestination(t *testing.T) {
	srcDir := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", srcDir, "", "", "")
	if err := src.(object.SupportSymlink).Symlink("missing", "link"); err != nil {
		t.Fatal(err)
	}
	obj, err := startObject(ctx, src, "link", true, false)
	if err != nil || obj == nil || !obj.IsSymlink() || obj.Key() != "link" {
		t.Fatalf("dangling link = %+v, %v", obj, err)
	}
	dstDir := t.TempDir() + "/"
	dst, _ := object.CreateStorage("file", dstDir, "", "", "")
	body := bytes.Repeat([]byte("x"), 2048)
	if err := os.WriteFile(dstDir+"link", body, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Start: "link", End: "link", MinSize: 1024, DeleteDst: true, Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true}
	syncErr := Sync(ctx, src, dst, cfg)
	got, readErr := os.ReadFile(dstDir + "link")
	if readErr != nil || !bytes.Equal(got, body) {
		t.Fatalf("destination file changed (sync err=%v read err=%v len=%d)", syncErr, readErr, len(got))
	}
}

func TestSyncIncludeAndExclude(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"
	config := &Config{
		Start:       "",
		End:         "",
		Threads:     50,
		ListThreads: 1,
		Update:      true,
		Perms:       true,
		Dry:         false,
		DeleteSrc:   false,
		DeleteDst:   false,
		Verbose:     false,
		Limit:       -1,
		Quiet:       true,
		MaxSize:     math.MaxInt64,
		Exclude:     []string{"1"},
	}
	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	b, _ := object.CreateStorage("file", tmpB, "", "", "")

	simple := []string{"a1/z1/z2", "a2", "ab1", "ab2", "b1", "b2", "c1", "c2"}
	testCases := []struct {
		srcKey, dstKey, args, want []string
		deleteDst                  bool
	}{
		{
			srcKey: simple,
			args:   []string{"--include", "xx*", "--include", "xxx*"},
			want:   []string{"a1/", "a1/z1/", "a1/z1/z2", "a2", "ab1", "ab2", "b1", "b2", "c1", "c2"},
		},
		{
			srcKey: simple,
			args:   []string{"--exclude", "a*", "--exclude", "c*"},
			want:   []string{"b1", "b2"},
		},
		{
			srcKey: simple,
			args:   []string{"--exclude", "a[1-2]", "--include", "a*"},
			want:   []string{"ab1", "ab2", "b1", "b2", "c1", "c2"},
		},
		{
			srcKey: simple,
			args:   []string{"--exclude", "ab?", "--include", "a*"},
			want:   []string{"a1/", "a1/z1/", "a1/z1/z2", "a2", "b1", "b2", "c1", "c2"},
		},
		{
			srcKey: simple,
			args:   []string{"--include", "a*", "--exclude", "c*"},
			want:   []string{"a1/", "a1/z1/", "a1/z1/z2", "a2", "ab1", "ab2", "b1", "b2"},
		},
		{
			srcKey: simple,
			args:   []string{"--exclude", "a*", "--exclude", "c*"},
			want:   []string{"b1", "b2"},
		},
		{
			srcKey: []string{"a1/b1/c1", "a1/b1/c2", "a1/b2/c1", "a1/b2/c2", "a2/b1/c2", "a3/b2/c2", "a4"},
			args:   []string{"--exclude", "a*/b[1-2]/c1", "--exclude", "a4"},
			want:   []string{"a1/", "a1/b1/", "a1/b1/c2", "a1/b2/", "a1/b2/c2", "a2/", "a2/b1/", "a2/b1/c2", "a3/", "a3/b2/", "a3/b2/c2"},
		},
		{
			srcKey:    []string{"dt=2026/part=1", "dt=2026/part=2", "keep"},
			dstKey:    []string{"dt=2026/save", "extra"},
			args:      []string{"--include=dt=2026/part=1", "--exclude=dt=2026/*"},
			deleteDst: true,
			want:      []string{"dt=2026/", "dt=2026/part=1", "dt=2026/save", "keep"},
		},
	}

	for _, testCase := range testCases {
		_ = os.RemoveAll(tmpA)
		_ = os.RemoveAll(tmpB)
		os.Args = testCase.args
		config.DeleteDst = testCase.deleteDst
		for _, k := range testCase.srcKey {
			if err := a.Put(ctx, k, strings.NewReader(k)); err != nil {
				t.Fatal(err)
			}
		}
		for _, k := range testCase.dstKey {
			if err := b.Put(ctx, k, strings.NewReader(k)); err != nil {
				t.Fatal(err)
			}
		}
		if err := Sync(ctx, a, b, config); err != nil {
			t.Fatalf("sync: %s", err)
		}

		bRes, _ := ListAll(b, "", "", "", true)
		var bKeys []string
		for obj := range bRes {
			bKeys = append(bKeys, obj.Key())
		}
		if !reflect.DeepEqual(bKeys[1:], testCase.want) {
			t.Errorf("sync args  %v, want %v, but get %v", os.Args, testCase.want, bKeys)
		}
	}
}

func TestParseRules(t *testing.T) {
	tests := []struct {
		args      []string
		wantRules []rule
	}{
		{
			args:      []string{"--include", "a"},
			wantRules: []rule{{pattern: "a", include: true}},
		},
		{
			args:      []string{"--exclude", "a", "--include", "b"},
			wantRules: []rule{{pattern: "a"}, {pattern: "b", include: true}},
		},
		{
			args:      []string{"--include", "a", "--test", "t", "--exclude", "b"},
			wantRules: []rule{{pattern: "a", include: true}, {pattern: "b"}},
		},
		{
			args:      []string{"--include", "a", "--test", "t", "--exclude"},
			wantRules: []rule{{pattern: "a", include: true}},
		},
		{
			args:      []string{"--include", "a", "--exclude", "b", "--include", "c", "--exclude", "d"},
			wantRules: []rule{{pattern: "a", include: true}, {pattern: "b"}, {pattern: "c", include: true}, {pattern: "d"}},
		},
		{
			args:      []string{"--include", "a", "--include", "b", "--test", "--exclude", "c", "--exclude", "d"},
			wantRules: []rule{{pattern: "a", include: true}, {pattern: "b", include: true}, {pattern: "c"}, {pattern: "d"}},
		},
		{
			args:      []string{"--include=a", "--include=b", "--exclude=c", "--exclude=d", "--test=aaa"},
			wantRules: []rule{{pattern: "a", include: true}, {pattern: "b", include: true}, {pattern: "c"}, {pattern: "d"}},
		},
		{
			args:      []string{"-include=a", "--test", "t", "--include=b", "--exclude=c", "-exclude="},
			wantRules: []rule{{pattern: "a", include: true}, {pattern: "b", include: true}, {pattern: "c"}},
		},
		{
			args:      []string{"--include=dt=2026/part=1", "-exclude=dt=2026/*", "--exclude", "x=y"},
			wantRules: []rule{{pattern: "dt=2026/part=1", include: true}, {pattern: "dt=2026/*"}, {pattern: "x=y"}},
		},
		{
			args:      []string{"--exclude=dt=[", "--include==", "--exclude=*"},
			wantRules: []rule{{pattern: "=", include: true}, {pattern: "*"}},
		},
	}
	for _, tt := range tests {
		if gotRules := parseIncludeRules(tt.args); !reflect.DeepEqual(gotRules, tt.wantRules) {
			t.Errorf("got %+v, want %+v", gotRules, tt.wantRules)
		}
	}
}

func TestSyncLink(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"

	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	a.Put(ctx, "a1", bytes.NewReader([]byte("test")))
	as := a.(object.SupportSymlink)
	as.Symlink(tmpA+"a1", "l1")
	as.Symlink("./../a1", "d1/l2")
	as.Symlink("./../notExist", "l3")

	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	bs := b.(object.SupportSymlink)
	bs.Symlink(tmpB+"a1", "l1")

	if err := Sync(ctx, a, b, &Config{
		Threads:     50,
		Update:      true,
		Perms:       true,
		ListThreads: 1,
		Links:       true,
		Quiet:       true,
		Limit:       -1,
		ForceUpdate: true,
		MaxSize:     math.MaxInt64,
	}); err != nil {
		t.Fatalf("sync: %s", err)
	}

	l1, err := bs.Readlink("l1")
	if err != nil || l1 != tmpA+"a1" {
		t.Fatalf("readlink: %s content: %s", err, l1)
	}
	content, err := b.Get(ctx, "l1", 0, -1)
	if err != nil {
		t.Fatalf("get content failed: %s", err)
	}
	if c, err := io.ReadAll(content); err != nil || string(c) != "test" {
		t.Fatalf("read content failed: err %s content %s", err, string(c))
	}

	l2, err := bs.Readlink("d1/l2")
	if err != nil || l2 != "./../a1" {
		t.Fatalf("readlink: %s", err)
	}
	content, err = b.Get(ctx, "d1/l2", 0, -1)
	if err != nil {
		t.Fatalf("content failed: %s", err)
	}
	if c, err := io.ReadAll(content); err != nil || string(c) != "test" {
		t.Fatalf("read content failed: err %s content %s", err, string(c))
	}

	l3, err := bs.Readlink("l3")
	if err != nil || l3 != "./../notExist" {
		t.Fatalf("readlink: %s", err)
	}
}

func TestSyncFilesFromSymlinkDirWithLinks(t *testing.T) {
	for _, entry := range []string{"dir-link"} { // TODO: "dir-link/" would failed
		t.Run(entry, func(t *testing.T) {
			srcDir := t.TempDir()
			dstDir := t.TempDir()
			filesFrom := srcDir + "/files-from"
			if err := os.WriteFile(filesFrom, []byte(entry+"\ndir1\n"), 0644); err != nil {
				t.Fatalf("write files-from: %s", err)
			}

			src, _ := object.CreateStorage("file", srcDir+"/", "", "", "")
			if err := src.Put(ctx, "dir1/file1", bytes.NewReader([]byte("test"))); err != nil {
				t.Fatalf("put file: %s", err)
			}
			if err := src.(object.SupportSymlink).Symlink("dir1", "dir-link"); err != nil {
				t.Fatalf("symlink dir-link: %s", err)
			}

			dst, _ := object.CreateStorage("file", dstDir+"/", "", "", "")
			if err := Sync(ctx, src, dst, &Config{
				Threads:     2,
				ListThreads: 1,
				Links:       true,
				Quiet:       true,
				FilesFrom:   filesFrom,
				Limit:       -1,
				MaxSize:     math.MaxInt64,
			}); err != nil {
				t.Fatalf("sync: %s", err)
			}

			target, err := os.Readlink(dstDir + "/dir-link")
			if err != nil {
				t.Fatalf("readlink dir-link: %s", err)
			}
			if target != "dir1" {
				t.Fatalf("dir-link target = %q, want %q", target, "dir1")
			}
			if _, err := dst.Head(ctx, "dir1/file1"); err != nil {
				t.Fatalf("head dir1/file1: %s", err)
			}
		})
	}
}

func TestSyncLinkWithOutFollow(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"

	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	a.Put(ctx, "a1", bytes.NewReader([]byte("test")))
	as := a.(object.SupportSymlink)
	as.Symlink(tmpA+"a1", "l1")
	as.Symlink("./../notExist", "l3")

	b, _ := object.CreateStorage("file", tmpB, "", "", "")

	if err := Sync(ctx, a, b, &Config{
		Threads:     50,
		ListThreads: 1,
		Update:      true,
		Perms:       true,
		Quiet:       true,
		ForceUpdate: true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
	}); err != nil {
		t.Fatalf("sync: %s", err)
	}
	content, err := b.Get(ctx, "l1", 0, -1)
	if err != nil {
		t.Fatalf("get content error: %s", err)
	}
	if c, err := io.ReadAll(content); err != nil || string(c) != "test" {
		t.Fatalf("read content error: %s", err)
	}

	if lstat, err := os.Lstat(tmpB + "l1"); err != nil && lstat.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("should follow link")
	}
	if _, err := os.Stat(tmpB + "l3"); !os.IsNotExist(err) {
		t.Fatalf("should not copy broken link")
	}
}

func TestSingleLink(t *testing.T) {
	tmpDir := t.TempDir()
	tmpA := tmpDir + "/a"
	tmpB := tmpDir + "/b"
	tmpTarget := tmpDir + "/aa"
	_ = os.Symlink(tmpTarget, tmpA)
	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	if err := Sync(ctx, a, b, &Config{
		Threads:     50,
		ListThreads: 1,
		Update:      true,
		Perms:       true,
		Links:       true,
		Quiet:       true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		ForceUpdate: true,
	}); err != nil {
		t.Fatalf("sync: %s", err)
	}
	readlink, _ := os.Readlink(tmpA)
	readlink2, err := os.Readlink(tmpB)
	if err != nil {
		t.Fatalf("sync err: %v", err)
	}

	if readlink != readlink2 || readlink != tmpTarget {
		t.Fatalf("sync link failed")
	}
}

func TestSyncCheckAllLink(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"

	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	a.Put(ctx, "a1", bytes.NewReader([]byte("test")))
	as := a.(object.SupportSymlink)
	as.Symlink(tmpA+"a1", "l1")

	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	bs := b.(object.SupportSymlink)
	bs.Symlink(tmpB+"a1", "l1")

	if err := Sync(ctx, a, b, &Config{
		Threads:     50,
		Perms:       true,
		Links:       true,
		Quiet:       true,
		ListThreads: 1,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		CheckAll:    true,
	}); err != nil {
		t.Fatalf("sync: %s", err)
	}

	l1, err := bs.Readlink("l1")
	if err != nil || l1 != tmpA+"a1" {
		t.Fatalf("readlink: %s content: %s", err, l1)
	}
	content, err := b.Get(ctx, "l1", 0, -1)
	if err != nil {
		t.Fatalf("get content failed: %s", err)
	}
	if c, err := io.ReadAll(content); err != nil || string(c) != "test" {
		t.Fatalf("read content failed: err %s content %s", err, string(c))
	}
}

func TestSyncCheckNewLink(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"

	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	a.Put(ctx, "a1", bytes.NewReader([]byte("test")))
	as := a.(object.SupportSymlink)
	as.Symlink(tmpA+"a1", "l1")

	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	bs := b.(object.SupportSymlink)

	if err := Sync(ctx, a, b, &Config{
		Threads:     50,
		Perms:       true,
		Links:       true,
		Quiet:       true,
		ListThreads: 1,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		CheckNew:    true,
	}); err != nil {
		t.Fatalf("sync: %s", err)
	}

	l1, err := bs.Readlink("l1")
	if err != nil || l1 != tmpA+"a1" {
		t.Fatalf("readlink: %s content: %s", err, l1)
	}
	content, err := b.Get(ctx, "l1", 0, -1)
	if err != nil {
		t.Fatalf("get content failed: %s", err)
	}
	if c, err := io.ReadAll(content); err != nil || string(c) != "test" {
		t.Fatalf("read content failed: err %s content %s", err, string(c))
	}
}

func TestLimits(t *testing.T) {
	tmpA := t.TempDir() + "/"
	tmpB := t.TempDir() + "/"
	tmpC := t.TempDir() + "/"
	a, _ := object.CreateStorage("file", tmpA, "", "", "")
	b, _ := object.CreateStorage("file", tmpB, "", "", "")
	c, _ := object.CreateStorage("file", tmpC, "", "", "")
	put := func(storage object.ObjectStorage, keys []string) {
		for _, key := range keys {
			if key != "" {
				_ = storage.Put(ctx, key, bytes.NewReader([]byte{}))
			}
		}
	}
	commonKeys := []string{"", "a1", "a2", "a3", "a4", "a5", "a6"}
	put(a, commonKeys)
	put(c, []string{"c1", "c2", "c3"})
	type subConfig struct {
		dst          object.ObjectStorage
		limit        int64
		deleteDst    bool
		expectedKeys []string
	}
	testCases := []subConfig{
		{b, 2, false, []string{"", "a1", "a2"}},
		{b, -1, false, commonKeys},
		{b, 0, false, commonKeys},
		{c, 7, true, append(commonKeys, "c2", "c3")},
	}
	config := &Config{
		Threads:     50,
		Update:      true,
		Perms:       true,
		MaxSize:     math.MaxInt64,
		ListThreads: 1,
	}
	setConfig := func(config *Config, subC subConfig) {
		config.Limit = subC.limit
		config.DeleteDst = subC.deleteDst
	}

	for _, tcase := range testCases {
		setConfig(config, tcase)
		if err := Sync(ctx, a, tcase.dst, config); err != nil {
			t.Fatalf("sync: %s", err)
		}

		all, err := ListAll(tcase.dst, "", "", "", true)
		if err != nil {
			t.Fatalf("list all b: %s", err)
		}

		err = testKeysEqual(all, tcase.expectedKeys)
		if err != nil {
			t.Fatalf("testKeysEqual fail: %s", err)
		}
	}
}

// Regression test for the shared --limit budget between source processing and
// destination-extra deletion. The budget is consumed by both deletions and
// synced source objects; a source object is only counted in total after it
// passes the limit check, so the run must not report it as "lost".
func TestSyncLimitDeleteDstBoundary(t *testing.T) {
	tmpSrc := t.TempDir() + "/"
	tmpDst := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", tmpSrc, "", "", "")
	dst, _ := object.CreateStorage("file", tmpDst, "", "", "")

	// Source has a single new file "a2" that does not exist on the destination.
	if err := src.Put(ctx, "a2", bytes.NewReader([]byte{})); err != nil {
		t.Fatalf("put src a2: %s", err)
	}
	// Destination has a single extra file "a1" (sorts before "a2") only on dst.
	if err := dst.Put(ctx, "a1", bytes.NewReader([]byte{})); err != nil {
		t.Fatalf("put dst a1: %s", err)
	}

	// With --limit 2 the budget is exactly enough to delete "a1" and copy "a2":
	// deleting "a1" consumes one unit and syncing "a2" consumes the last one.
	// The current source object "a2" must still be synced rather than dropped.
	config := &Config{
		Threads:     50,
		Update:      true,
		Perms:       true,
		MaxSize:     math.MaxInt64,
		ListThreads: 1,
		DeleteDst:   true,
		Limit:       2,
	}
	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("sync: %s", err)
	}

	all, err := ListAll(dst, "", "", "", true)
	if err != nil {
		t.Fatalf("list all dst: %s", err)
	}
	if err := testKeysEqual(all, []string{"", "a2"}); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}
}

// When --limit stops a partial sync before an extra destination directory is
// emptied, deleting the directory is deferred rather than reported as a
// failure. A later unlimited sync can remove the remaining contents and the
// directory itself.
func TestSyncLimitDeleteDstDefersNonEmptyDir(t *testing.T) {
	t.Cleanup(func() {
		dstDelayDelMu.Lock()
		dstDelayDel = nil
		dstDelayDelMu.Unlock()
	})
	tmpSrc := t.TempDir() + "/"
	tmpDst := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", tmpSrc, "", "", "")
	dst, _ := object.CreateStorage("file", tmpDst, "", "", "")

	if err := dst.Put(ctx, "extra/file", bytes.NewReader([]byte("data"))); err != nil {
		t.Fatalf("put dst extra/file: %s", err)
	}

	config := &Config{
		Threads:     1,
		ListThreads: 1,
		Update:      true,
		Dirs:        true,
		DeleteDst:   true,
		Limit:       2,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	}
	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("sync with exhausted limit: %s", err)
	}

	all, err := ListAll(dst, "", "", "", true)
	if err != nil {
		t.Fatalf("list all dst: %s", err)
	}
	if err := testKeysEqual(all, []string{"", "extra/", "extra/file"}); err != nil {
		t.Fatalf("partial sync should retain non-empty directory: %s", err)
	}
}

// Regression test: while deleting an extra dst object consumes part of the
// --limit budget, the producer must still scan dstkeys to locate the current
// source object's matching dst. Otherwise the object is treated as missing on
// dst and gets copied/overwritten, breaking --ignore-existing (and similarly
// --existing/--update).
func TestSyncLimitDeleteDstIgnoreExisting(t *testing.T) {
	tmpSrc := t.TempDir() + "/"
	tmpDst := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", tmpSrc, "", "", "")
	dst, _ := object.CreateStorage("file", tmpDst, "", "", "")

	// Source has "a2" with new content.
	if err := src.Put(ctx, "a2", bytes.NewReader([]byte("new"))); err != nil {
		t.Fatalf("put src a2: %s", err)
	}
	// Destination has an extra "a1" (sorts before "a2") and an existing "a2"
	// with different content that --ignore-existing must preserve.
	if err := dst.Put(ctx, "a1", bytes.NewReader([]byte{})); err != nil {
		t.Fatalf("put dst a1: %s", err)
	}
	if err := dst.Put(ctx, "a2", bytes.NewReader([]byte("old"))); err != nil {
		t.Fatalf("put dst a2: %s", err)
	}

	// With --limit 2, deleting "a1" consumes one unit and locating/skipping the
	// matching "a2" consumes the last one. The current source object "a2"
	// already exists on dst, so --ignore-existing must skip it rather than
	// overwrite it.
	config := &Config{
		Threads:        50,
		Perms:          true,
		MaxSize:        math.MaxInt64,
		ListThreads:    1,
		DeleteDst:      true,
		IgnoreExisting: true,
		Limit:          2,
	}
	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("sync: %s", err)
	}

	all, err := ListAll(dst, "", "", "", true)
	if err != nil {
		t.Fatalf("list all dst: %s", err)
	}
	if err := testKeysEqual(all, []string{"", "a2"}); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}
	c, err := dst.Get(ctx, "a2", 0, -1)
	if err != nil {
		t.Fatalf("get dst a2: %s", err)
	}
	data, _ := io.ReadAll(c)
	if string(data) != "old" {
		t.Fatalf("a2 should be preserved by --ignore-existing, got %q", string(data))
	}
}

// Regression test for the "leftover dst" branch: a dst object retained from a
// previous source iteration is deleted as extra for the current source object,
// consuming part of the --limit budget. The producer must still scan dstkeys to
// find the current object's matching dst instead of treating it as missing, so
// that --ignore-existing is honored (the same applies to --existing/--update).
func TestSyncLimitDeleteDstLeftoverIgnoreExisting(t *testing.T) {
	tmpSrc := t.TempDir() + "/"
	tmpDst := t.TempDir() + "/"
	src, _ := object.CreateStorage("file", tmpSrc, "", "", "")
	dst, _ := object.CreateStorage("file", tmpDst, "", "", "")

	// Source: "a1" (new on dst) and "a4" (also present on dst).
	if err := src.Put(ctx, "a1", bytes.NewReader([]byte("a1"))); err != nil {
		t.Fatalf("put src a1: %s", err)
	}
	if err := src.Put(ctx, "a4", bytes.NewReader([]byte("new"))); err != nil {
		t.Fatalf("put src a4: %s", err)
	}
	// Destination: extra "a2" (sorts between a1 and a4) and existing "a4".
	if err := dst.Put(ctx, "a2", bytes.NewReader([]byte{})); err != nil {
		t.Fatalf("put dst a2: %s", err)
	}
	if err := dst.Put(ctx, "a4", bytes.NewReader([]byte("old"))); err != nil {
		t.Fatalf("put dst a4: %s", err)
	}

	// Processing "a1" reads and retains dst "a2" (a2 > a1). When processing
	// "a4", the retained "a2" is deleted as extra, which consumes one unit of
	// the shared budget (limit 3 = copy a1 + delete a2 + sync a4). The matching
	// dst "a4" must still be located so --ignore-existing skips it instead of
	// overwriting.
	config := &Config{
		Threads:        50,
		Perms:          true,
		MaxSize:        math.MaxInt64,
		ListThreads:    1,
		DeleteDst:      true,
		IgnoreExisting: true,
		Limit:          3,
	}
	if err := Sync(ctx, src, dst, config); err != nil {
		t.Fatalf("sync: %s", err)
	}

	all, err := ListAll(dst, "", "", "", true)
	if err != nil {
		t.Fatalf("list all dst: %s", err)
	}
	if err := testKeysEqual(all, []string{"", "a1", "a4"}); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}
	c, err := dst.Get(ctx, "a4", 0, -1)
	if err != nil {
		t.Fatalf("get dst a4: %s", err)
	}
	data, _ := io.ReadAll(c)
	if string(data) != "old" {
		t.Fatalf("a4 should be preserved by --ignore-existing, got %q", string(data))
	}
}

func testKeysEqual(objsCh <-chan object.Object, expectedKeys []string) error {
	var gottenKeys []string
	for obj := range objsCh {
		gottenKeys = append(gottenKeys, obj.Key())
	}
	if len(gottenKeys) != len(expectedKeys) {
		return fmt.Errorf("expected {%s}, got {%s}", strings.Join(expectedKeys, ", "),
			strings.Join(gottenKeys, ", "))
	}

	for idx, key := range gottenKeys {
		if key != expectedKeys[idx] {
			return fmt.Errorf("expected {%s}, got {%s}", strings.Join(expectedKeys, ", "),
				strings.Join(gottenKeys, ", "))
		}
	}
	return nil
}

func TestMatchObjects(t *testing.T) {
	type tcase struct {
		rules []rule
		key   string
		want  bool
	}
	tests := []tcase{
		{rules: []rule{{pattern: "a*"}}, key: "a1"},
		{rules: []rule{{pattern: "a*/b*"}}, key: "a1/b1"},
		{rules: []rule{{pattern: "/a*"}}, key: "/a1"},
		{rules: []rule{{pattern: "/a"}}, key: "/a1", want: true},
		{rules: []rule{{pattern: "/a/b/c"}}, key: "/a1", want: true},
		{rules: []rule{{pattern: "a*/b?"}}, key: "a1/b1/c2/d1"},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/", want: true},
		{rules: []rule{{pattern: "a*/b?/c.txt"}}, key: "a1/b1", want: true},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/b1/"},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/b1/c.txt"},
		{rules: []rule{{pattern: "a*/"}}, key: "a1/b1"},
		{rules: []rule{{pattern: "a*/b*/"}}, key: "a1/b1/c1/d.txt/"},
		{rules: []rule{{pattern: "/a*/b*"}}, key: "/a1/b1/c1/d.txt/"},
		{rules: []rule{{pattern: "a*/b*/c"}}, key: "a1/b1/c1/d.txt/", want: true},
		{rules: []rule{{pattern: "a"}}, key: "a/b/c/d/"},
		{rules: []rule{{pattern: "a.go", include: true}, {pattern: "pkg"}}, key: "a/pkg/c/a.go"},
		{rules: []rule{{pattern: "a"}, {pattern: "pkg", include: true}}, key: "a/pkg/c/a.go"},
		{rules: []rule{{pattern: "a.go", include: true}, {pattern: "pkg"}}, key: "", want: true},
		{rules: []rule{{pattern: "a", include: true}, {pattern: "b/"}, {pattern: "c", include: true}}, key: "a/b/c"},
		{rules: []rule{{pattern: "a/", include: true}, {pattern: "a"}}, key: "a/b", want: true},
		{rules: []rule{{pattern: "/***"}}, key: "a"},
		{rules: []rule{{pattern: "/***"}}, key: "a/b"},
		{rules: []rule{{pattern: "/a/***"}}, key: "a/"},
		{rules: []rule{{pattern: "/a/***"}}, key: "a/b"},
		{rules: []rule{{pattern: "/a/***"}}, key: "a/b/c"},
		{rules: []rule{{pattern: "/a/***"}}, key: "b/a/", want: true},
		{rules: []rule{{pattern: "a/***"}}, key: "a/"},
		{rules: []rule{{pattern: "a/***"}}, key: "a/b"},
		{rules: []rule{{pattern: "a/***"}}, key: "a/b/c"},
		{rules: []rule{{pattern: "a/***"}}, key: "d/a/b/c"},
		{rules: []rule{{pattern: "a/***"}}, key: "a", want: true},
		{rules: []rule{{pattern: "a/***"}}, key: "ba", want: true},
		{rules: []rule{{pattern: "a/***"}}, key: "ba/", want: true},
		{rules: []rule{{pattern: "*/a/***"}}, key: "/a/"},
		{rules: []rule{{pattern: "*/a/***"}}, key: "b/a/"},
		{rules: []rule{{pattern: "*/a/***"}}, key: "b/a/c"},
		{rules: []rule{{pattern: "/*/a/***"}}, key: "/b/a/"},
		{rules: []rule{{pattern: "/*/a/***"}}, key: "/b/a/c"},
		{rules: []rule{{pattern: "/*/a/***"}}, key: "c/b/a/", want: true},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/b"},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/d/b"},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/d/e/b"},
		{rules: []rule{{pattern: "/**/b"}}, key: "a/c/b"},
		{rules: []rule{{pattern: "/**/b"}}, key: "a/c/d/b/"},
		{rules: []rule{{pattern: "a**/b"}}, key: "a/c/d/b/"},
		{rules: []rule{{pattern: "a**/b"}}, key: "a/c/d/ab/", want: true},
		{rules: []rule{{pattern: "a**b"}}, key: "a/c/d/b/"},
		{rules: []rule{{pattern: "a**b"}}, key: "b/c/d/b/", want: true},
		{rules: []rule{{pattern: "a?**"}}, key: "a/a", want: true},
		{rules: []rule{{pattern: "**a"}}, key: "a"},
		{rules: []rule{{pattern: "a**"}}, key: "a"},
		{rules: []rule{{pattern: "a**a"}}, key: "a", want: true},
		{rules: []rule{{pattern: "aa**a"}}, key: "aa", want: true},
		{rules: []rule{{pattern: "**/d2/**a"}}, key: "/d2/d3/1a"},
		{rules: []rule{{pattern: "**/d2/**a"}}, key: "d2/d3/1a"},
		{rules: []rule{{pattern: "a/**/a"}}, key: "a", want: true},
		{rules: []rule{{pattern: "a/**/a"}}, key: "a/", want: true},
		{rules: []rule{{pattern: "**aa**", include: true}, {pattern: "a"}}, key: "aa/a", want: true},
	}
	for _, c := range tests {
		if got := matchLeveledPath(c.rules, c.key); got != c.want {
			t.Errorf("matchKey(%+v, %s) = %v, want %v", c.rules, c.key, got, c.want)
		}
	}
}

func TestMatchFullPatch(t *testing.T) {
	type tcase struct {
		rules []rule
		key   string
	}
	matchedCases := []tcase{
		{rules: []rule{{pattern: "a"}}, key: "b/a"},
		{rules: []rule{{pattern: "a*"}}, key: "a1"},
		{rules: []rule{{pattern: "a*/b*"}}, key: "a1/b1"},
		{rules: []rule{{pattern: "/a*"}}, key: "/a1"},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/b1/"},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/b"},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/d/b"},
		{rules: []rule{{pattern: "a/**/b"}}, key: "a/c/d/e/b"},
		{rules: []rule{{pattern: "/**/b"}}, key: "a/c/b"},
		{rules: []rule{{pattern: "a**/b"}}, key: "a/c/d/b"},
		{rules: []rule{{pattern: "a**b"}}, key: "a/c/d/b"},
		{rules: []rule{{pattern: "**a"}}, key: "a"},
		{rules: []rule{{pattern: "a**"}}, key: "a"},
		{rules: []rule{{pattern: "**/d2/**a"}}, key: "/d2/d3/1a"},
		{rules: []rule{{pattern: "**/d2/**a"}}, key: "d2/d3/1a"},
	}
	for _, c := range matchedCases {
		if got := matchFullPath(c.rules, c.key); got != false {
			t.Errorf("matchKey(%+v, %s) = %v, want %v", c.rules, c.key, got, false)
		}
	}
	unmatchedCases := []tcase{
		{rules: []rule{{pattern: "/a"}}, key: "/a1"},
		{rules: []rule{{pattern: "a*/b?"}}, key: "a1/b1/c2/d1"},
		{rules: []rule{{pattern: "/a/b/c"}}, key: "/a1"},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/"},
		{rules: []rule{{pattern: "a*/b?/c.txt"}}, key: "a1/b1"},
		{rules: []rule{{pattern: "a*/b?/"}}, key: "a1/b1/c.txt"},
		{rules: []rule{{pattern: "a*/"}}, key: "a1/b1"},
		{rules: []rule{{pattern: "a*/b*/"}}, key: "a1/b1/c1/d.txt/"},
		{rules: []rule{{pattern: "/a*/b*"}}, key: "/a1/b1/c1/d.txt/"},
		{rules: []rule{{pattern: "a"}}, key: "a/b/c/d/"},
		{rules: []rule{{pattern: "a*/b*/c"}}, key: "a1/b1/c1/d.txt/"},
		{rules: []rule{{pattern: "a**/b"}}, key: "a/c/d/ab/"},
		{rules: []rule{{pattern: "a**b"}}, key: "b/c/d/b"},
		{rules: []rule{{pattern: "/**/b"}}, key: "a/c/d/b/"},
		{rules: []rule{{pattern: "a?**"}}, key: "a/a"},
		{rules: []rule{{pattern: "a**a"}}, key: "a"},
		{rules: []rule{{pattern: "aa**a"}}, key: "aa"},
		{rules: []rule{{pattern: "a/**/a"}}, key: "a"},
		{rules: []rule{{pattern: "a/**/a"}}, key: "a/"},
		{rules: []rule{{pattern: "**aa**", include: true}, {pattern: "a"}}, key: "aa/a"},
	}
	for _, c := range unmatchedCases {
		if got := matchFullPath(c.rules, c.key); got != true {
			t.Errorf("matchKey(%+v, %s) = %v, want %v", c.rules, c.key, got, true)
		}
	}
}

func TestParseFilterRule(t *testing.T) {
	type tcase struct {
		args  []string
		rules []rule
	}
	cases := []tcase{
		{[]string{"--include", "a"}, []rule{{pattern: "a", include: true}}},
		{[]string{"--exclude", "a", "--include", "b"}, []rule{{pattern: "a"}, {pattern: "b", include: true}}},
		{[]string{"--include", "a", "--test", "t", "--exclude", "b"}, []rule{{pattern: "a", include: true}, {pattern: "b"}}},
		{[]string{"--include=a", "--test", "t", "--exclude"}, []rule{{pattern: "a", include: true}}},
		{[]string{"--include", "a", "--test", "t", "--exclude"}, []rule{{pattern: "a", include: true}}},
		{[]string{"-include=", "a", "--test", "t", "--exclude=*"}, []rule{{pattern: "*"}}},
	}

	for _, c := range cases {
		if got := parseIncludeRules(c.args); !reflect.DeepEqual(got, c.rules) {
			t.Errorf("parseIncludeRules(%+v) = %v, want %v", c.args, got, c.rules)
		}
	}
}

type mockObject struct {
	size  int64
	mtime time.Time
}

func (o *mockObject) Key() string          { return "" }
func (o *mockObject) IsDir() bool          { return false }
func (o *mockObject) IsSymlink() bool      { return false }
func (o *mockObject) Size() int64          { return o.size }
func (o *mockObject) Mtime() time.Time     { return o.mtime }
func (o *mockObject) StorageClass() string { return "" }
func (o *mockObject) Status() string       { return "" }

func TestFilterSizeAndAge(t *testing.T) {
	config := &Config{
		MaxSize: 100,
		MinSize: 10,
		MaxAge:  time.Second * 100,
		MinAge:  time.Second * 10,
	}
	now := time.Now()
	if !filterKey(&mockObject{10, now.Add(-time.Second * 15)}, now, nil, config) {
		t.Fatalf("filterKey failed")
	}
	if filterKey(&mockObject{200, now.Add(-time.Second * 200)}, now, nil, config) {
		t.Fatalf("filterKey should fail")
	}

	config = &Config{
		MaxSize:   math.MaxInt64,
		StartTime: time.Now().Add(-time.Hour),
		EndTime:   time.Now().Add(-time.Minute),
	}
	if !filterKey(&mockObject{200, now.Add(-time.Minute * 30)}, now, nil, config) {
		t.Fatalf("filterKey fail")
	}

	if filterKey(&mockObject{200, now.Add(-time.Hour * 2)}, now, nil, config) {
		t.Fatalf("filterKey should fail")
	}
}

// nolint:errcheck
func TestSyncEncrypt(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %s", err)
	}
	kc := object.NewRSAEncryptor(rsaKey)
	enc, err := object.NewDataEncryptor(kc, object.AES256GCM_RSA)
	if err != nil {
		t.Fatalf("create encryptor: %s", err)
	}

	// sync plaintext src -> encrypted dst
	src, _ := object.CreateStorage("mem", "", "", "", "")
	dst, _ := object.CreateStorage("mem", "", "", "", "")

	testData := map[string]string{
		"file1.txt":     "hello world",
		"dir/file2.txt": "foo bar baz",
		"empty.txt":     "x",
	}
	for k, v := range testData {
		src.Put(ctx, k, bytes.NewReader([]byte(v)))
	}

	encDst := object.NewChunkedEncrypted(dst, enc)
	if err := Sync(ctx, src, encDst, &Config{
		Threads:     10,
		ListThreads: 1,
		Update:      true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	}); err != nil {
		t.Fatalf("sync to encrypted dst: %s", err)
	}

	// Verify dst has encrypted data (raw read should differ from plaintext)
	for k, v := range testData {
		r, err := dst.Get(ctx, k, 0, -1)
		if err != nil {
			t.Fatalf("get raw %s: %s", k, err)
		}
		raw, _ := io.ReadAll(r)
		if string(raw) == v {
			t.Fatalf("data for %s should be encrypted but got plaintext", k)
		}
	}

	// sync encrypted src -> plaintext dst (decrypt)
	dst2, _ := object.CreateStorage("mem", "", "", "", "")
	encSrc := object.NewChunkedEncrypted(dst, enc)
	if err := Sync(ctx, encSrc, dst2, &Config{
		Threads:     10,
		ListThreads: 1,
		Update:      true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	}); err != nil {
		t.Fatalf("sync from encrypted src: %s", err)
	}

	// Verify dst2 has original plaintext
	for k, v := range testData {
		r, err := dst2.Get(ctx, k, 0, -1)
		if err != nil {
			t.Fatalf("get decrypted %s: %s", k, err)
		}
		data, _ := io.ReadAll(r)
		if string(data) != v {
			t.Fatalf("decrypted %s: got %q, want %q", k, string(data), v)
		}
	}

	// decrypt with wrong key should fail
	rsaKey2, _ := rsa.GenerateKey(rand.Reader, 2048)
	kc2 := object.NewRSAEncryptor(rsaKey2)
	enc2, _ := object.NewDataEncryptor(kc2, object.AES256GCM_RSA)
	wrongSrc := object.NewChunkedEncrypted(dst, enc2)
	dst3, _ := object.CreateStorage("mem", "", "", "", "")
	err = Sync(ctx, wrongSrc, dst3, &Config{
		Threads:     10,
		ListThreads: 1,
		Update:      true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	})
	// Sync should complete but with failures (wrong key can't decrypt)
	ch, _ := ListAll(dst3, "", "", "", true)
	var count int
	for range ch {
		count++
	}
	if count == len(testData) {
		t.Fatalf("decrypting with wrong key should not produce all files")
	}
}

// nolint:errcheck
func TestSyncEncryptLargeFile(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %s", err)
	}
	kc := object.NewRSAEncryptor(rsaKey)
	enc, err := object.NewDataEncryptor(kc, object.AES256GCM_RSA)
	if err != nil {
		t.Fatalf("create encryptor: %s", err)
	}

	src, _ := object.CreateStorage("mem", "", "", "", "")
	dst, _ := object.CreateStorage("mem", "", "", "", "")

	// Create a large file that spans multiple chunks (>8 MiB)
	largeData := make([]byte, 9<<20) // 9 MiB
	for i := range largeData {
		largeData[i] = byte(i % 253)
	}
	src.Put(ctx, "large.bin", bytes.NewReader(largeData))

	encDst := object.NewChunkedEncrypted(dst, enc)
	if err := Sync(ctx, src, encDst, &Config{
		Threads:     10,
		ListThreads: 1,
		Update:      true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	}); err != nil {
		t.Fatalf("sync large file to encrypted dst: %s", err)
	}

	// Verify encrypted data differs from plaintext
	r, err := dst.Get(ctx, "large.bin", 0, -1)
	if err != nil {
		t.Fatalf("get raw large.bin: %s", err)
	}
	raw, _ := io.ReadAll(r)
	if bytes.Equal(raw, largeData) {
		t.Fatalf("large file should be encrypted")
	}

	// Decrypt back
	dst2, _ := object.CreateStorage("mem", "", "", "", "")
	encSrc := object.NewChunkedEncrypted(dst, enc)
	if err := Sync(ctx, encSrc, dst2, &Config{
		Threads:     10,
		ListThreads: 1,
		Update:      true,
		Limit:       -1,
		MaxSize:     math.MaxInt64,
		Quiet:       true,
	}); err != nil {
		t.Fatalf("sync large file from encrypted src: %s", err)
	}

	r, err = dst2.Get(ctx, "large.bin", 0, -1)
	if err != nil {
		t.Fatalf("get decrypted large.bin: %s", err)
	}
	got, _ := io.ReadAll(r)
	if !bytes.Equal(got, largeData) {
		t.Fatalf("decrypted large file mismatch: got %d bytes, want %d", len(got), len(largeData))
	}
}

type progressReaderFunc func([]byte) (int, error)

func (f progressReaderFunc) Read(b []byte) (int, error) { return f(b) }

func TestWithProgressLimitsActualBytes(t *testing.T) {
	const readSize = 1 << 20
	local := ratelimit.NewBucket(time.Hour, 2*readSize)
	oldLimiter, oldCopiedBytes := limiter, copiedBytes
	limiter, copiedBytes = &mixedLimiter{local: local}, nil
	t.Cleanup(func() { limiter, copiedBytes = oldLimiter, oldCopiedBytes })

	data := []byte("abc")
	source := bytes.NewReader(data)
	readErr := errors.New("source read failed")
	wantTokens := int64(2*readSize - len(data))
	r := newProgressReader(progressReaderFunc(func(b []byte) (int, error) {
		if got := local.Available(); got != wantTokens {
			t.Fatalf("tokens before source read: got %d, want %d", got, wantTokens)
		}
		n, err := source.Read(b[:1])
		if source.Len() == 0 && n > 0 {
			err = readErr
		}
		return n, err
	}), int64(len(data)))
	b := make([]byte, readSize)
	for _, wantErr := range []error{nil, nil, readErr} {
		if n, err := r.Read(b); n != 1 || err != wantErr {
			t.Fatalf("read: got (%d, %v), want (1, %v)", n, err, wantErr)
		}
	}
	if n, err := r.Read(b); n != 0 || err != io.EOF {
		t.Fatalf("final read: got (%d, %v), want (0, EOF)", n, err)
	}
	if got := local.Available(); got != wantTokens {
		t.Fatalf("tokens after EOF: got %d, want %d", got, wantTokens)
	}
}

func TestCopyLimitsSmallObject(t *testing.T) {
	const readSize = 1 << 20
	cases := []struct {
		name string
		body string
		size int64
		// wantTokens is the exact reservation expected, or -1 when the size is
		// unknown and only the copied content matters.
		wantTokens int64
	}{
		{"empty", "", 0, 0},
		{"tiny", "x", 1, 1},
		{"unknownSize", "hello", -1, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			local := ratelimit.NewBucket(time.Hour, 2*readSize)
			oldLimiter, oldCopiedBytes := limiter, copiedBytes
			limiter, copiedBytes = &mixedLimiter{local: local}, nil
			t.Cleanup(func() { limiter, copiedBytes = oldLimiter, oldCopiedBytes })

			src, err := object.CreateStorage("mem", "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			dst, err := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := src.Put(ctx, "key", strings.NewReader(c.body)); err != nil {
				t.Fatal(err)
			}
			if _, err := doCopySingle0(src, dst, "key", c.size, false); err != nil {
				t.Fatal(err)
			}

			in, err := dst.Get(ctx, "key", 0, -1)
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			got, err := io.ReadAll(in)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.body {
				t.Fatalf("copied content: got %q, want %q", got, c.body)
			}
			if c.wantTokens >= 0 {
				if used := int64(2*readSize) - local.Available(); used != c.wantTokens {
					t.Fatalf("reserved tokens: got %d, want %d", used, c.wantTokens)
				}
			}
		})
	}
}

// TestMixedLimiterFailover verifies that the global traffic control takes
// precedence, falls back to the local bwlimit when the global service is
// unavailable, and switches back to the global limit once it recovers.
func TestMixedLimiterFailover(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	var granted atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var in req
		_ = json.Unmarshal(body, &in)
		if in.Bytes > 0 {
			granted.Add(in.Bytes)
		}
		out, _ := json.Marshal(resp{Granted: in.Bytes, Expired: 1000})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	gLimit := &globalLimit{address: srv.URL}
	gLimit.healthy.Store(true)
	// a tiny local limit as fallback
	bps := float64(1e6)
	local := ratelimit.NewBucketWithRate(bps, int64(bps))
	l := &mixedLimiter{global: gLimit, local: local}

	// while healthy, the global service should be used
	l.Wait(1024)
	if granted.Load() == 0 {
		t.Fatalf("expected global service to be used while healthy")
	}
	if !gLimit.healthy.Load() {
		t.Fatalf("expected global limit to stay healthy")
	}

	// take the service down: the next Wait should mark it unhealthy and fall back
	up.Store(false)
	before := granted.Load()
	l.Wait(1 << 20) // exhausts remaining balance and triggers a failing request
	if gLimit.healthy.Load() {
		t.Fatalf("expected global limit to become unhealthy after failure")
	}
	// subsequent waits must not increase granted (global is skipped)
	l.Wait(1024)
	if granted.Load() != before {
		t.Fatalf("expected global service to be skipped while unhealthy")
	}

	// bring the service back and probe for recovery
	up.Store(true)
	gLimit.lastProbe = time.Time{} // allow immediate probe
	gLimit.checkBalance()
	if !gLimit.healthy.Load() {
		t.Fatalf("expected global limit to recover after service is back")
	}
}

// TestGlobalLimitDrainWaitersOnFailure verifies that when the traffic-control
// service becomes unavailable, the waiters already queued behind the head do
// NOT each issue their own failing request. Only the first waiter that detects
// the failure hits the (dead) service; the rest drain immediately and fall
// back to the local bwlimit.
func TestGlobalLimitDrainWaitersOnFailure(t *testing.T) {
	var down atomic.Bool
	var downReqs atomic.Int64
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			downReqs.Add(1)
			<-release // simulate an unresponsive/hung service
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var in req
		_ = json.Unmarshal(body, &in)
		out, _ := json.Marshal(resp{Granted: in.Bytes, Expired: 1000})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
	}))
	defer srv.Close()

	g := &globalLimit{address: srv.URL}
	g.healthy.Store(true)

	down.Store(true)
	const n = 5
	results := make(chan bool, n)
	for i := 0; i < n; i++ {
		go func() { results <- g.wait(1 << 20) }()
	}

	// wait until all goroutines are queued: the head is hung in request() while
	// the others block as waiters behind it.
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.Lock()
		nw := len(g.waiters)
		g.Unlock()
		if nw == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiters did not queue up in time, got %d/%d", nw, n)
		}
		time.Sleep(time.Millisecond)
	}

	// release the hung request so the head fails and the queue drains.
	close(release)
	for i := 0; i < n; i++ {
		if ok := <-results; ok {
			t.Fatalf("expected wait to fall back (return false) while service is down")
		}
	}

	if got := downReqs.Load(); got != 1 {
		t.Fatalf("expected only 1 request to the down service, got %d", got)
	}
	if g.healthy.Load() {
		t.Fatalf("expected global limit to be marked unhealthy")
	}
}

func TestCopyDataTempFileFallback(t *testing.T) {
	missing := t.TempDir() + "/missing"
	t.Setenv("TMPDIR", missing)
	t.Setenv("TMP", missing) // Windows

	// A sharded store takes the temporary file path even with in-memory shards.
	store, err := object.NewSharded("mem", "dst-%d", "", "", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	oldConcurrent, oldCopiedBytes := concurrent, copiedBytes
	t.Cleanup(func() { concurrent, copiedBytes = oldConcurrent, oldCopiedBytes })
	copiedBytes = nil

	synctest.Test(t, func(t *testing.T) {
		// Leave room for both prefetched blocks so a regression fails without hanging.
		concurrent = make(chan int, 3)
		src := &zeroStore{store}
		dst := &hookPutStore{ObjectStorage: store, onPut: func(string) {
			synctest.Wait()
			if n := len(concurrent); n != 1 {
				t.Errorf("fallback holds %d slots, want 1", n)
			}
		}}
		const size = maxBlock + 1
		if _, err := CopyData(src, dst, "key", size, false); err != nil {
			t.Fatal(err)
		}
		if n := len(concurrent); n != 0 {
			t.Fatalf("fallback retained %d slots", n)
		}
		obj, err := dst.Head(ctx, "key")
		if err != nil || obj.Size() != size {
			t.Fatalf("copied object: %v, error: %v", obj, err)
		}
	})
}

func TestCopyDataWithoutProgress(t *testing.T) {
	savedCopied, savedCopiedBytes := copied, copiedBytes
	copied, copiedBytes = nil, nil
	defer func() { copied, copiedBytes = savedCopied, savedCopiedBytes }()

	src, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatalf("create src: %s", err)
	}
	dst, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatalf("create dst: %s", err)
	}
	data := bytes.Repeat([]byte("juicefs"), 50)
	if err = src.Put(ctx, "backup", bytes.NewReader(data)); err != nil {
		t.Fatalf("put: %s", err)
	}
	wantChksum := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))

	settleGoroutines := func() {
		runtime.GC()
		time.Sleep(300 * time.Millisecond)
		runtime.GC()
	}
	settleGoroutines()
	base := runtime.NumGoroutine()

	const cycles = 50
	for i := 0; i < cycles; i++ {
		chksum, err := CopyData(src, dst, "backup", int64(len(data)), true)
		if err != nil {
			t.Fatalf("CopyData: %s", err)
		}
		if chksum != wantChksum {
			t.Fatalf("checksum mismatch: got %d, want %d", chksum, wantChksum)
		}
	}

	settleGoroutines()
	if leaked := runtime.NumGoroutine() - base; leaked > cycles/10 {
		t.Fatalf("leaked %d goroutines after %d CopyData calls", leaked, cycles)
	}
}

type hookPutStore struct {
	object.ObjectStorage
	onPut func(key string)
}

func (s *hookPutStore) Put(ctx context.Context, key string, in io.Reader, getters ...object.AttrGetter) error {
	if s.onPut != nil {
		s.onPut(key)
	}
	return s.ObjectStorage.Put(ctx, key, in, getters...)
}

type zeroStore struct{ object.ObjectStorage }

func (s *zeroStore) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	return io.NopCloser(io.LimitReader(progressReaderFunc(func(p []byte) (int, error) {
		clear(p)
		return len(p), nil
	}), limit)), nil
}

type multipartHookStore struct {
	object.ObjectStorage
	onUploadPart                      func()
	creates, parts, aborts, completes atomic.Int32
}

func (s *multipartHookStore) Limits() object.Limits {
	return object.Limits{IsSupportMultipartUpload: true, MinPartSize: defaultPartSize, MaxPartSize: 5 << 30, MaxPartCount: 10000}
}

func (s *multipartHookStore) CreateMultipartUpload(ctx context.Context, key string) (*object.MultipartUpload, error) {
	s.creates.Add(1)
	return &object.MultipartUpload{MinPartSize: defaultPartSize, MaxCount: 10000, UploadID: "upload"}, nil
}

func (s *multipartHookStore) UploadPart(ctx context.Context, key string, uploadID string, num int, body []byte) (*object.Part, error) {
	s.parts.Add(1)
	if s.onUploadPart != nil {
		s.onUploadPart()
	}
	return &object.Part{Num: num, Size: len(body), ETag: strconv.Itoa(num)}, nil
}

func (s *multipartHookStore) AbortUpload(ctx context.Context, key string, uploadID string) {
	s.aborts.Add(1)
}

func (s *multipartHookStore) CompleteUpload(ctx context.Context, key string, uploadID string, parts []*object.Part) error {
	s.completes.Add(1)
	return nil
}

func TestSyncCancel(t *testing.T) {
	t.Run("checkpoint and resume", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "", "", "", "")
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		keys := make([]string, 10)
		for i := range keys {
			keys[i] = fmt.Sprintf("f-%02d", i)
		}
		putObjects(t, src, keys...)

		syncCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var puts atomic.Int32
		var firstKey string
		dst := &hookPutStore{
			ObjectStorage: dstBase,
			onPut: func(key string) {
				if !strings.HasPrefix(key, checkpointPrefix) && puts.Add(1) == 1 {
					firstKey = key
					cancel()
				}
			},
		}

		cfg := newTestConfig()
		cfg.Threads, cfg.ListThreads, cfg.CheckpointInterval = 1, 1, time.Hour
		if err := Sync(syncCtx, src, dst, cfg); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if n := puts.Load(); n != 1 {
			t.Fatalf("expected only 1 in-flight Put, got %d", n)
		}
		ckptKey := generateCheckpointKey(src.String(), dst.String(), cfg)
		assertDstHasKeys(t, dstBase, firstKey, ckptKey)

		if err := Sync(ctx, src, dstBase, cfg); err != nil {
			t.Fatalf("resume Sync: %v", err)
		}
		assertDstHasKeys(t, dstBase, keys...)
		if _, err := dstBase.Head(ctx, ckptKey); !os.IsNotExist(err) {
			t.Fatalf("expected checkpoint deleted after resume, got err: %v", err)
		}
	})

	t.Run("parent prefix without pending keys", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "", "", "", "")
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		keys := make([]string, 0, 3*maxResults+1)
		for i := 0; i < 3*maxResults; i++ {
			keys = append(keys, fmt.Sprintf("d%04d/f", i))
		}
		keys = append(keys, "root-file")
		putObjects(t, src, keys...)

		syncCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var puts atomic.Int32
		dst := &hookPutStore{
			ObjectStorage: dstBase,
			onPut: func(key string) {
				if !strings.HasPrefix(key, checkpointPrefix) && puts.Add(1) == 1 {
					cancel()
				}
			},
		}
		cfg := newTestConfig()
		cfg.Threads, cfg.ListThreads, cfg.ListDepth, cfg.CheckpointInterval = 1, 4, 1, time.Hour
		if err := Sync(syncCtx, src, dst, cfg); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if err := Sync(ctx, src, dstBase, cfg); err != nil {
			t.Fatalf("resume Sync: %v", err)
		}
		assertDstHasKeys(t, dstBase, keys...)
	})

	t.Run("multipart abort without checkpoint", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "", "", "", "")
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		if err := src.Put(ctx, "k", bytes.NewReader(make([]byte, 3*defaultPartSize))); err != nil {
			t.Fatalf("put: %v", err)
		}
		syncCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		dst := &multipartHookStore{ObjectStorage: dstBase, onUploadPart: cancel}

		cfg := &Config{Threads: 1, ListThreads: 1, MaxSize: math.MaxInt64, Limit: -1, Quiet: true}
		if err := Sync(syncCtx, src, dst, cfg); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if p, c, a, f := dst.parts.Load(), dst.completes.Load(), dst.aborts.Load(), failed.Current(); p != 1 || c != 0 || a != 1 || f != 0 {
			t.Fatalf("got %d parts, %d completes, %d aborts, %d failed", p, c, a, f)
		}
	})

	t.Run("multipart keep with checkpoint", func(t *testing.T) {
		oldConcurrent := concurrent
		concurrent = make(chan int, 1)
		t.Cleanup(func() { concurrent = oldConcurrent })

		mem, _ := object.CreateStorage("mem", "", "", "", "")
		putObjects(t, mem, "k", "k0")
		src := &zeroStore{mem}
		dstBase, _ := object.CreateStorage("mem", "", "", "", "")
		dst := &multipartHookStore{ObjectStorage: dstBase}
		size := int64(multipartCheckpointThreshold + defaultPartSize)
		mtime := time.Now()
		uploads := newWorkerMultipartUploads()

		for round := int32(1); round <= 2; round++ {
			stopCtx, cancel := context.WithCancel(context.Background())
			dst.onUploadPart = cancel
			_, err := copyData(stopCtx, src, dst, "k", size, mtime, false, uploads)
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("round %d: expected context.Canceled, got %v", round, err)
			}
			if p, c, a, cr := dst.parts.Load(), dst.completes.Load(), dst.aborts.Load(), dst.creates.Load(); p != round || c != 0 || a != 0 || cr != 1 {
				t.Fatalf("round %d: got %d parts, %d completes, %d aborts, %d creates", round, p, c, a, cr)
			}
			if uploads.FindMultipartUpload("k", size, mtime) == nil {
				t.Fatalf("round %d: expected multipart upload kept for resume", round)
			}
		}

		// cancelled before any part completes: abort and don't keep an empty upload
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		dst0 := &multipartHookStore{ObjectStorage: dstBase}
		if _, err := copyData(cancelledCtx, src, dst0, "k0", size, mtime, false, uploads); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if dst0.aborts.Load() != 1 || uploads.FindMultipartUpload("k0", size, mtime) != nil {
			t.Fatalf("expected zero-part upload aborted and cleared, aborts=%d", dst0.aborts.Load())
		}
	})

	t.Run("dst cancel does not fake EOF", func(t *testing.T) {
		src, _ := object.CreateStorage("mem", "", "", "", "")
		dst, _ := object.CreateStorage("mem", "", "", "", "")
		putObjects(t, src, "a")
		obj, _ := src.Head(ctx, "a")

		cfg := newTestConfig()
		cfg.Existing = true
		ckptMgr := NewCheckpointManager(src, dst, cfg)

		srckeys := make(chan object.Object, 1)
		srckeys <- obj
		close(srckeys)
		dstkeys := make(chan object.Object)
		tasks := make(chan object.Object, 1)

		pCtx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(10 * time.Millisecond)
			cancel()
			close(dstkeys)
		}()
		if err := produce(pCtx, tasks, srckeys, dstkeys, cfg, ckptMgr, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if last := ckptMgr.GetLastListedKey(""); last != "" {
			t.Fatalf("expected LastListedKey untouched on dst cancel, got %q", last)
		}
	})
}

type permDenyListStore struct {
	object.ObjectStorage
	deny     map[string]error
	denyHead map[string]error
}

func (s *permDenyListStore) Head(ctx context.Context, key string) (object.Object, error) {
	if err := s.denyHead[key]; err != nil {
		return nil, err
	}
	return s.ObjectStorage.Head(ctx, key)
}

func (s *permDenyListStore) List(ctx context.Context, prefix, startAfter, token, delimiter string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if delimiter != "/" {
		return nil, false, "", utils.ErrNotSUP
	}
	if err, ok := s.deny[prefix]; ok {
		return nil, false, "", err
	}
	return s.ObjectStorage.List(ctx, prefix, startAfter, token, delimiter, limit, followLink)
}

func (s *permDenyListStore) ListAll(ctx context.Context, prefix, marker string, followLink bool) (<-chan object.Object, error) {
	return nil, utils.ErrNotSUP
}

func TestSyncKeyRangeStartPermission(t *testing.T) {
	base, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	dst, _ := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
	putObjects(t, base, "secret/file", "z")
	src := &permDenyListStore{
		ObjectStorage: base,
		deny:          map[string]error{"secret/file": os.ErrPermission, "secret/": os.ErrPermission},
		denyHead:      map[string]error{"secret/file": os.ErrPermission},
	}
	cfg := newTestConfig()
	cfg.Start, cfg.ListThreads = "secret/file", 1
	if err := Sync(ctx, src, dst, cfg); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Sync returned %v, want start key permission error", err)
	}
	ckpt, err := NewCheckpointManager(src, dst, cfg).Load()
	if err != nil {
		t.Fatal(err)
	}
	if root := ckpt.PrefixState[""]; root == nil || root.ListDone {
		t.Fatal("expected an unfinished root prefix in the saved checkpoint")
	}
}

func TestSyncPermissionDeniedDir(t *testing.T) {
	resetGlobals := func() {
		srcDelayDelMu.Lock()
		srcDelayDel = nil
		srcDelayDelMu.Unlock()
		dstDelayDelMu.Lock()
		dstDelayDel = nil
		dstDelayDelMu.Unlock()
		failed = nil
	}
	defer resetGlobals()

	assertExists := func(t *testing.T, s object.ObjectStorage, key string) {
		t.Helper()
		if _, err := s.Head(ctx, key); err != nil {
			t.Fatalf("expected %s to exist, got err: %s", key, err)
		}
	}

	cases := []struct {
		name        string
		deny        map[string]error
		listThreads int
		listDepth   int
		deleteDst   bool
		dry         bool
		wantCopied  bool
	}{
		{
			name:        "normal-single",
			deny:        map[string]error{"secret/": os.ErrPermission},
			listThreads: 1,
			listDepth:   1,
			wantCopied:  true,
		},
		{
			name:        "delete-dst-single",
			deny:        map[string]error{"secret/": os.ErrPermission},
			listThreads: 1,
			listDepth:   1,
			deleteDst:   true,
			wantCopied:  true,
		},
		{
			name:        "delete-dst-parallel",
			deny:        map[string]error{"secret/": os.ErrPermission, "nested/secret/": os.ErrPermission},
			listThreads: 2,
			listDepth:   1,
			deleteDst:   true,
			wantCopied:  true,
		},
		{
			name:        "delete-dst-parallel-depth2-dry",
			deny:        map[string]error{"secret/": os.ErrPermission},
			listThreads: 2,
			listDepth:   2,
			deleteDst:   true,
			dry:         true,
		},
		{
			name:        "normal-root",
			deny:        map[string]error{"": os.ErrPermission},
			listThreads: 1,
			listDepth:   1,
		},
		{
			name:        "delete-dst-root",
			deny:        map[string]error{"": os.ErrPermission},
			listThreads: 1,
			listDepth:   1,
			deleteDst:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetGlobals()
			srcBase, err := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			if err != nil {
				t.Fatalf("create src: %s", err)
			}
			dst, err := object.CreateStorage("file", t.TempDir()+"/", "", "", "")
			if err != nil {
				t.Fatalf("create dst: %s", err)
			}
			for _, k := range []string{"a.txt", "nested/ok.txt", "nested/secret/deep.txt", "secret/keep.txt", "z.txt"} {
				if err := srcBase.Put(ctx, k, bytes.NewReader([]byte("src:"+k))); err != nil {
					t.Fatalf("put src %s: %s", k, err)
				}
			}
			for _, k := range []string{"extra.txt", "nested/secret/deep.txt", "secret/keep.txt", "zzz_extra.txt"} {
				if err := dst.Put(ctx, k, bytes.NewReader([]byte("dst:"+k))); err != nil {
					t.Fatalf("put dst %s: %s", k, err)
				}
			}

			src := &permDenyListStore{ObjectStorage: srcBase, deny: tc.deny}
			cfg := &Config{
				Threads:     2,
				ListThreads: tc.listThreads,
				ListDepth:   tc.listDepth,
				Dirs:        true,
				DeleteDst:   tc.deleteDst,
				Dry:         tc.dry,
				Limit:       -1,
				MaxSize:     math.MaxInt64,
			}
			err = Sync(ctx, src, dst, cfg)
			if tc.deleteDst {
				if err == nil {
					t.Fatalf("expected Sync with --delete-dst to fail on unreadable source dir")
				}
			} else if err != nil {
				t.Fatalf("Sync failed: %s", err)
			}

			assertExists(t, dst, "secret/keep.txt")
			assertExists(t, dst, "nested/secret/deep.txt")
			if tc.listThreads == 1 {
				assertExists(t, dst, "zzz_extra.txt")
			}
			if tc.wantCopied {
				assertExists(t, dst, "a.txt")
				assertExists(t, dst, "nested/ok.txt")
				assertExists(t, dst, "z.txt")
			}
		})
	}
}

func TestShouldRetry(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{context.Canceled, false},
		{utils.ErrSkipped, false},
		{utils.ErrExtlink, false},
		{utils.ErrUnsafeKey, false},
		{&os.PathError{Op: "open", Path: "/x", Err: syscall.ENOENT}, false},
		{&os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}, false},
		{&os.PathError{Op: "write", Path: "/x", Err: syscall.ENOSPC}, false},
		{&net.OpError{Op: "write", Net: "tcp", Err: &os.SyscallError{Syscall: "write", Err: syscall.EPIPE}}, true},
		{&net.OpError{Op: "read", Net: "tcp", Err: &os.SyscallError{Syscall: "read", Err: syscall.ECONNRESET}}, true},
		{&net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ENETUNREACH}}, true},
		{syscall.EPIPE, true},
		{syscall.ECONNRESET, true},
		{syscall.ECONNREFUSED, true},
		{syscall.ECONNABORTED, true},
		{syscall.EAGAIN, true},
		{syscall.EINTR, true},
		{syscall.EBUSY, true},
		{syscall.ETIMEDOUT, true},
		{syscall.EIO, true},
		{context.DeadlineExceeded, true},
		{io.EOF, true},
		{io.ErrUnexpectedEOF, true},
		{errors.New("unknown"), true},
	}
	for _, c := range cases {
		if got := shouldRetry(c.err); got != c.want {
			t.Errorf("shouldRetry(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

type inclusiveFlatStore struct {
	object.ObjectStorage
	keys []string
	// splitMarker reports an inclusive page that contains only the marker,
	// then the following keys on the next token.
	splitMarker bool
}

func (s *inclusiveFlatStore) ListAll(context.Context, string, string, bool) (<-chan object.Object, error) {
	return nil, utils.ErrNotSUP
}

func (s *inclusiveFlatStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]object.Object, bool, string, error) {
	if delimiter != "" {
		return nil, false, "", utils.ErrNotSUP
	}
	var objs []object.Object
	for _, key := range s.keys {
		if prefix != "" && !strings.HasPrefix(key, prefix) {
			continue
		}
		if marker != "" && key < marker {
			continue
		}
		obj, err := s.Head(ctx, key)
		if err != nil {
			return nil, false, "", err
		}
		objs = append(objs, obj)
	}
	if s.splitMarker && marker != "" && token == "" {
		for _, obj := range objs {
			if obj.Key() == marker {
				return []object.Object{obj}, true, "cont", nil
			}
		}
	}
	if s.splitMarker && token == "cont" {
		if marker == "" {
			if len(objs) == 0 {
				return nil, false, "", nil
			}
			return objs[:1], true, "cont", nil
		}
		var rest []object.Object
		for _, obj := range objs {
			if obj.Key() > marker {
				rest = append(rest, obj)
			}
		}
		return rest, false, "", nil
	}
	return objs, false, "", nil
}

func TestFlatPageSuppressesInclusiveStart(t *testing.T) {
	src, _ := object.CreateStorage("mem", "flat-src", "", "", "")
	dstBase, _ := object.CreateStorage("mem", "flat-dst", "", "", "")
	putObjects(t, src, "a", "b")
	putObjects(t, dstBase, "a", "b")
	dst := &inclusiveFlatStore{ObjectStorage: dstBase, keys: []string{"a", "b"}}
	cfg := &Config{
		Start: "a", End: "b", DeleteDst: true,
		Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true,
	}
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	assertDstHasKeys(t, dstBase, "a", "b")
}

func TestFlatPageSoleKeyIsNotDeleted(t *testing.T) {
	src, _ := object.CreateStorage("mem", "flat-one-src", "", "", "")
	dstBase, _ := object.CreateStorage("mem", "flat-one-dst", "", "", "")
	putObjects(t, src, "a")
	putObjects(t, dstBase, "a")
	dst := &inclusiveFlatStore{ObjectStorage: dstBase, keys: []string{"a"}}
	cfg := &Config{
		Start: "a", End: "a", DeleteDst: true,
		Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true,
	}
	if err := Sync(ctx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	assertDstHasKeys(t, dstBase, "a")
}

func TestFlatPageExclusiveResumeSkipsStart(t *testing.T) {
	base, _ := object.CreateStorage("mem", "flat-resume", "", "", "")
	putObjects(t, base, "a", "b", "c")
	store := &inclusiveFlatStore{ObjectStorage: base, keys: []string{"a", "b", "c"}}
	ch, err := listAll(ctx, store, "", "a", "c", true, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := collectKeys(t, ch); !reflect.DeepEqual(got, []string{"b", "c"}) {
		t.Fatalf("exclusive resume got %q", got)
	}
}

func TestFlatPageRetainsSoleMarker(t *testing.T) {
	base, _ := object.CreateStorage("mem", "flat-sole", "", "", "")
	putObjects(t, base, "a", "b")
	store := &inclusiveFlatStore{ObjectStorage: base, keys: []string{"a", "b"}, splitMarker: true}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ch, err := listAll(listCtx, store, "", "a", "b", true, false, "")
	if err != nil {
		t.Fatal(err)
	}
	got := collectKeys(t, ch)
	if listCtx.Err() != nil {
		t.Fatalf("listing stalled while retaining marker, got %q", got)
	}
	if !reflect.DeepEqual(got, []string{"b"}) {
		t.Fatalf("sole marker page got %q, want [b]", got)
	}
}

// b2MarkerStore lists from the marker inclusively, drops that name, and ignores
// the continuation token. A one-entry probe therefore repeats an empty page.
type b2MarkerStore struct {
	object.ObjectStorage
	keys []string
}

func (s *b2MarkerStore) ListAll(context.Context, string, string, bool) (<-chan object.Object, error) {
	return nil, utils.ErrNotSUP
}

func (s *b2MarkerStore) List(_ context.Context, prefix, startAfter, _ string, _ string, limit int64, _ bool) ([]object.Object, bool, string, error) {
	var matched []string
	for _, key := range s.keys {
		if prefix != "" && !strings.HasPrefix(key, prefix) {
			continue
		}
		if startAfter != "" && key < startAfter {
			continue
		}
		matched = append(matched, key)
	}
	window := matched
	var next string
	if limit > 0 && int64(len(window)) > limit {
		next = window[limit]
		window = window[:limit]
	}
	objs := make([]object.Object, 0, len(window))
	for _, key := range window {
		if startAfter != "" && key <= startAfter {
			continue
		}
		objs = append(objs, &obj{key: key, size: 1, isDir: strings.HasSuffix(key, "/")})
	}
	return objs, next != "", next, nil
}

func TestB2ParentProbeAdvancesPastMarker(t *testing.T) {
	base, _ := object.CreateStorage("mem", "b2-src", "", "", "")
	putObjects(t, base, "dir", "dir/a")
	src := &b2MarkerStore{ObjectStorage: base, keys: []string{"dir", "dir/a"}}
	obj, err := startObject(ctx, src, "dir/", true, false)
	if err != nil {
		t.Fatalf("lookup start dir/: %v", err)
	}
	if obj != nil {
		t.Fatalf("directory object dir/ should be absent, got %s", obj.Key())
	}
	dst, _ := object.CreateStorage("mem", "b2-dst", "", "", "")
	cfg := &Config{
		Start: "dir/", End: "dir/a",
		Threads: 1, ListThreads: 1, Limit: -1, MaxSize: math.MaxInt64, Quiet: true,
	}
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := Sync(listCtx, src, dst, cfg); err != nil {
		t.Fatal(err)
	}
	assertDstHasKeys(t, dst, "dir/a")
	if _, err := dst.Head(ctx, "dir"); !os.IsNotExist(err) {
		t.Fatalf("object dir outside the range was copied: %v", err)
	}
}
