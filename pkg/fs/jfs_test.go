/*
 * JuiceFS, Copyright 2020 Juicedata, Inc.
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
package fs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
)

func listAll(ctx context.Context, s object.ObjectStorage, prefix, marker string, limit int64) ([]object.Object, error) {
	ch, err := object.ListAll(ctx, s, prefix, marker, true)
	if err != nil {
		return nil, err
	}
	objs := make([]object.Object, 0)
	for obj := range ch {
		if len(objs) < int(limit) {
			objs = append(objs, obj)
		}
	}
	return objs, nil
}

func testKeysEqual(objs []object.Object, expectedKeys []string) error {
	gottenKeys := make([]string, len(objs))
	for idx, obj := range objs {
		gottenKeys[idx] = obj.Key()
	}
	if len(gottenKeys) != len(expectedKeys) {
		return fmt.Errorf("Expected {%s}, got {%s}", strings.Join(expectedKeys, ", "),
			strings.Join(gottenKeys, ", "))
	}

	for idx, key := range gottenKeys {
		if key != expectedKeys[idx] {
			return fmt.Errorf("Expected {%s}, got {%s}", strings.Join(expectedKeys, ", "),
				strings.Join(gottenKeys, ", "))
		}
	}
	return nil
}

// copied from pkg/object/filesystem_test.go
// testUnsafeKeys checks that keys escaping the root are rejected before touching the storage.
func testUnsafeKeys(t *testing.T, s object.ObjectStorage) {
	ctx := context.Background()
	bad := "../unsafe"
	unsafe := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, utils.ErrUnsafeKey) {
			t.Fatalf("%s: got %v, want ErrUnsafeKey", op, err)
		}
	}
	optional := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, utils.ErrNotSUP) {
			unsafe(op, err)
		}
	}
	_, err := s.Head(ctx, bad)
	unsafe("Head", err)
	_, err = s.Get(ctx, bad, 0, -1)
	unsafe("Get", err)
	unsafe("Put", s.Put(ctx, bad, bytes.NewReader(nil)))
	unsafe("Put NUL", s.Put(ctx, "x/\x00", bytes.NewReader(nil)))
	unsafe("Delete", s.Delete(ctx, bad))
	_, _, _, err = s.List(ctx, "../", "", "", "/", 10, true)
	unsafe("List", err)
	optional("Copy", s.Copy(ctx, "copied", bad))
	if fs, ok := object.As[object.FileSystem](s); ok {
		optional("Chmod", fs.Chmod(bad, 0755))
		optional("Chown", fs.Chown(bad, "nobody", "nogroup"))
		optional("Chtimes", fs.Chtimes(bad, time.Now()))
	}
	if ss, ok := object.As[object.SupportSymlink](s); ok {
		optional("Symlink", ss.Symlink("x/x.txt", bad))
		_, err = ss.Readlink(bad)
		optional("Readlink", err)
	}
}

// copied from pkg/object/filesystem_test.go
func testFileSystem(t *testing.T, s object.ObjectStorage) {
	ctx := context.Background()
	keys := []string{
		"x/",
		"x/x.txt",
		"xy.txt",
		"xyz/",
		"xyz/xyz.txt",
	}
	// initialize directory tree
	for _, key := range keys {
		if err := s.Put(ctx, key, bytes.NewReader([]byte{})); err != nil {
			t.Fatalf("PUT object `%s` failed: %q", key, err)
		}
	}
	if o, err := s.Head(ctx, "x/"); err != nil {
		t.Fatalf("Head x/: %s", err)
	} else if f, ok := o.(object.File); !ok {
		t.Fatalf("Head should return File")
	} else if !f.IsDir() {
		t.Fatalf("x/ should be a dir")
	}
	testUnsafeKeys(t, s)
	// cleanup
	defer func() {
		// delete reversely, directory only can be deleted when it's empty
		objs, err := listAll(ctx, s, "", "", 100)
		if err != nil {
			t.Fatalf("listall failed: %s", err)
		}
		gottenKeys := make([]string, len(objs))
		for idx, obj := range objs {
			gottenKeys[idx] = obj.Key()
		}
		idx := len(gottenKeys) - 1
		for ; idx >= 0; idx-- {
			if err := s.Delete(ctx, gottenKeys[idx]); err != nil {
				t.Fatalf("DELETE object `%s` failed: %q", gottenKeys[idx], err)
			}
		}
	}()
	objs, err := listAll(ctx, s, "x/", "", 100)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys := []string{"x/", "x/x.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}
	// a marker before the prefix should not hide the directory itself
	for _, marker := range []string{"a", "x"} {
		objs, err = listAll(ctx, s, "x/", marker, 100)
		if err != nil {
			t.Fatalf("list with marker %q failed: %s", marker, err)
		}
		if err = testKeysEqual(objs, expectedKeys); err != nil {
			t.Fatalf("list with marker %q: %s", marker, err)
		}
	}
	if objs, _, _, err = s.List(ctx, "x/", "x/", "", "/", 100, true); err != nil {
		t.Fatalf("list with marker x/ failed: %s", err)
	} else if err = testKeysEqual(objs, []string{"x/x.txt"}); err != nil {
		t.Fatalf("list with marker x/: %s", err)
	}
	// the directory itself should count towards the limit
	for _, start := range []string{"", "a"} {
		var paged []object.Object
		for marker, more := start, true; more; {
			var page []object.Object
			if page, more, _, err = s.List(ctx, "x/", marker, "", "/", 1, true); err != nil {
				t.Fatalf("list with limit 1 failed: %s", err)
			}
			if len(page) > 1 {
				t.Fatalf("list with limit 1 returned %d objects", len(page))
			}
			if len(page) > 0 {
				marker = page[0].Key()
			}
			paged = append(paged, page...)
		}
		if err = testKeysEqual(paged, expectedKeys); err != nil {
			t.Fatalf("list with limit 1 from %q: %s", start, err)
		}
	}

	objs, err = listAll(ctx, s, "x", "", 100)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys = []string{"x/", "x/x.txt", "xy.txt", "xyz/", "xyz/xyz.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}

	objs, err = listAll(ctx, s, "xy", "", 100)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys = []string{"xy.txt", "xyz/", "xyz/xyz.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}

	if ss, ok := object.As[object.SupportSymlink](s); ok {
		// a< a- < a/ < a0    <    b< b- < b/ < b0
		_ = s.Put(ctx, "a-", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "a0", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "b-", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "b0", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "xyz/ol1/p.txt", bytes.NewReader([]byte{}))
		if err = ss.Symlink("./xyz/ol1/", "a"); err != nil {
			t.Fatalf("symlink a %s", err)
		}
		if target, err := ss.Readlink("a"); err != nil || target != "./xyz/ol1/" {
			t.Fatalf("readlink a %s %s", target, err)
		}
		if err = ss.Symlink("/xyz/notExist/", "b"); err != nil {
			t.Fatalf("symlink b %s", err)
		}
		if target, err := ss.Readlink("b"); err != nil || target != "/xyz/notExist/" {
			t.Fatalf("readlink b %s %s", target, err)
		}
		head, err := s.Head(ctx, "a")
		if err != nil || !head.IsSymlink() {
			t.Fatalf("head a %s %s", head, err)
		}
		ss.Symlink("notExit", "brokenLink")
		_, err = s.Head(ctx, "brokenLink")
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("head b %s %s", head, err)
		}
		s.Delete(ctx, "brokenLink")
		objs, err = listAll(ctx, s, "", "", 100)
		if err != nil {
			t.Fatalf("listall failed: %s", err)
		}
		expectedKeys = []string{"", "a-", "a/", "a/p.txt", "a0", "b", "b-", "b0", "x/", "x/x.txt", "xy.txt", "xyz/", "xyz/ol1/", "xyz/ol1/p.txt", "xyz/xyz.txt"}
		if err = testKeysEqual(objs, expectedKeys); err != nil {
			t.Fatalf("testKeysEqual fail: %s", err)
		}
	}

	// put a file with very long name
	longName := strings.Repeat("a", 255)
	if err := s.Put(ctx, "dir/"+longName, bytes.NewReader([]byte{0})); err != nil {
		t.Fatalf("PUT a file with long name `%s` failed: %q", longName, err)
	}
}

type putTestMeta struct {
	meta.Meta
	calls []string
}

func (m *putTestMeta) Close(ctx meta.Context, inode Ino) syscall.Errno {
	m.calls = append(m.calls, "Close")
	return m.Meta.Close(ctx, inode)
}

func (m *putTestMeta) Unlink(ctx meta.Context, parent Ino, name string, skipCheckTrash ...bool) syscall.Errno {
	m.calls = append(m.calls, "Unlink")
	return m.Meta.Unlink(ctx, parent, name, skipCheckTrash...)
}

func TestJFSPutReadError(t *testing.T) {
	fs := createTestFS(t)
	m := &putTestMeta{Meta: fs.m}
	fs.m = m
	store := &juiceFS{jfs: fs}
	in := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if err := store.Put(context.Background(), "file", in); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Put returned %v, want unexpected EOF", err)
	}
	if want := []string{"Close", "Unlink"}; !slices.Equal(m.calls, want) {
		t.Fatalf("Put cleanup calls = %v, want %v", m.calls, want)
	}
}

func TestJFS(t *testing.T) {
	m := meta.NewClient("memkv://", nil)
	format := &meta.Format{
		Name:      "test",
		BlockSize: 4096,
		Capacity:  1 << 30,
		DirStats:  true,
	}
	_ = m.Init(format, true)
	var conf = vfs.Config{
		Meta: meta.DefaultConf(),
		Chunk: &chunk.Config{
			BlockSize:   format.BlockSize << 10,
			MaxUpload:   1,
			MaxDownload: 200,
			BufferSize:  100 << 20,
		},
		DirEntryTimeout: time.Millisecond * 100,
		EntryTimeout:    time.Millisecond * 100,
		AttrTimeout:     time.Millisecond * 100,
		AccessLog:       filepath.Join(t.TempDir(), "juicefs.access.log"),
	}
	objStore, _ := object.CreateStorage("mem", "", "", "", "")
	store := chunk.NewCachedStore(objStore, *conf.Chunk, nil)
	jfs, err := NewFileSystem(&conf, m, store, nil)
	if err != nil {
		t.Fatalf("initialize  failed: %s", err)
	}

	pid, uid, gid = uint32(os.Getpid()), uint32(utils.GetCurrentUID()), uint32(utils.GetCurrentGID())
	jstore := &juiceFS{object.DefaultObjectStorage{}, "test", uint16(utils.GetUmask()), jfs}
	testFileSystem(t, jstore)
	testFileSystem(t, object.WithPrefix(jstore, "unittest/"))

	// the jfs storage must be registered by pkg/fs itself, which is all the Java SDK imports
	metaURL := "sqlite3://" + filepath.Join(t.TempDir(), "jfs.db")
	m = meta.NewClient(metaURL, nil)
	if err = m.Init(&meta.Format{Name: "jfs-test", UUID: uuid.New().String(), Storage: "mem", BlockSize: 4096}, false); err != nil {
		t.Fatalf("format: %s", err)
	}
	_ = m.Shutdown()
	vol, err := object.CreateStorage("jfs", metaURL, "", "", "")
	if err != nil {
		t.Fatalf("create jfs storage: %s", err)
	}
	defer object.Shutdown(vol)
	if vol.String() != "jfs://jfs-test/" {
		t.Fatalf("jfs storage: %s", vol)
	}
	ctx := context.Background()
	if err = vol.Put(ctx, "d/f", bytes.NewReader([]byte("hello"))); err != nil {
		t.Fatalf("put: %s", err)
	}
	r, err := vol.Get(ctx, "d/f", 0, -1)
	if err != nil {
		t.Fatalf("get: %s", err)
	}
	defer r.Close()
	if data, err := io.ReadAll(r); err != nil || string(data) != "hello" {
		t.Fatalf("read %q: %v", data, err)
	}

	jfsFS, ok := object.As[object.FileSystem](vol)
	if !ok {
		t.Fatalf("jfs should implement FileSystem")
	}
	for _, tc := range []struct {
		owner string
		group string
	}{
		{"4294967296", "0"},
		{"0", "4294967296"},
		{"-2", "0"},
		{"0", "-4294967296"},
	} {
		if err := jfsFS.Chown("d/f", tc.owner, tc.group); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("Chown(%q, %q) = %v, want not found error", tc.owner, tc.group, err)
		}
	}

	t.Run("no read amplification", func(t *testing.T) {
		m := meta.NewClient("memkv://", nil)
		format := &meta.Format{
			Name:        "amp-test",
			UUID:        uuid.New().String(),
			BlockSize:   4096,
			Compression: "lz4",
			Capacity:    1 << 30,
		}
		if err := m.Init(format, true); err != nil {
			t.Fatal(err)
		}
		raw, err := object.CreateStorage("mem", "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		counting := &countingObjectStorage{ObjectStorage: raw}
		chunkConf := DefaultChunkConf(format)
		store := chunk.NewCachedStore(counting, *chunkConf, nil)
		jfs, err := NewFileSystem(&vfs.Config{
			Meta:   meta.DefaultConf(),
			Format: *format,
			Chunk:  chunkConf,
		}, m, store, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer jfs.Close()
		jstore := &juiceFS{object.DefaultObjectStorage{}, format.Name, uint16(utils.GetUmask()), jfs}

		data := bytes.Repeat([]byte("0123456789abcdef"), (384<<10)/16)
		size := int64(len(data))
		if err := jstore.Put(ctx, "src", bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		src, err := jstore.Get(ctx, "src", 0, size)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		if err := jstore.Put(ctx, "dst", io.LimitReader(src, size)); err != nil {
			t.Fatal(err)
		}
		if gets := counting.gets.Load(); gets != 1 {
			t.Fatalf("copy 384 KiB: got %d object GETs, want 1", gets)
		}
		dst, err := jstore.Get(ctx, "dst", 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer dst.Close()
		if got, err := io.ReadAll(dst); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("dst content mismatch: err=%v len=%d", err, len(got))
		}
	})
}

type countingObjectStorage struct {
	object.ObjectStorage
	gets atomic.Int64
}

func (c *countingObjectStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	c.gets.Add(1)
	return c.ObjectStorage.Get(ctx, key, off, limit, getters...)
}
