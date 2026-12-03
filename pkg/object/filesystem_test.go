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

package object

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
)

func testKeysEqual(objs []Object, expectedKeys []string) error {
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

func TestDisk2(t *testing.T) {
	diskPath := t.TempDir() + "/"
	s, _ := newDisk(diskPath, "", "", "")
	s = WithPrefix(s, "prefix/")
	testFileSystem(t, s)
}

func TestCifs2(t *testing.T) { //skip mutate
	if os.Getenv("CIFS_ADDR") == "" {
		fmt.Println("skip CIFS test")
		t.SkipNow()
	}
	cifs, err := newCifs(os.Getenv("CIFS_ADDR"), os.Getenv("CIFS_USER"), os.Getenv("CIFS_PASSWORD"), "")
	if err != nil {
		t.Fatalf("create: %s", err)
	}
	testFileSystem(t, cifs)
}

func TestHDFS2(t *testing.T) { //skip mutate
	if os.Getenv("HDFS_ADDR") == "" {
		t.Skip()
	}
	dfs, _ := newHDFS(os.Getenv("HDFS_ADDR"), "testUser1", "", "")
	testFileSystem(t, dfs)
}

func TestNFS2(t *testing.T) { //skip mutate
	if os.Getenv("NFS_ADDR") == "" {
		t.SkipNow()
	}
	b, err := newNFSStore(os.Getenv("NFS_ADDR"), os.Getenv("NFS_ACCESS_KEY"), os.Getenv("NFS_SECRET_KEY"), "")
	if err != nil {
		t.Fatal(err)
	}
	testFileSystem(t, b)
}

func TestCheckKey(t *testing.T) {
	for key, unsafe := range map[string]bool{
		"":         false,
		"a/b":      false,
		"a/":       false,
		"a//b":     false,
		"./a":      false,
		"x..y":     false,
		"..a/b..":  false,
		"/abs":     false,
		"..":       true,
		"../a":     true,
		"a/../b":   true,
		"a/..":     true,
		"a/b\x00c": true,
		"..\\a":    runtime.GOOS == "windows",
		"a\\..\\b": runtime.GOOS == "windows",
	} {
		if err := CheckKey(key); (err != nil) != unsafe {
			t.Errorf("CheckKey(%q) = %v, want unsafe=%v", key, err, unsafe)
		}
	}
}

// testUnsafeKeys checks that keys escaping the root are rejected before touching the storage.
func testUnsafeKeys(t *testing.T, s ObjectStorage) {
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
	if _, ok := s.(*cifsStore); ok {
		unsafe("Put SMB backslash", s.Put(ctx, `..\unsafe`, bytes.NewReader(nil)))
	}
	unsafe("Put NUL", s.Put(ctx, "x/\x00", bytes.NewReader(nil)))
	unsafe("Delete", s.Delete(ctx, bad))
	_, _, _, err = s.List(ctx, "../", "", "", "/", 10, true)
	unsafe("List", err)
	optional("Copy", s.Copy(ctx, "copied", bad))
	if fs, ok := s.(FileSystem); ok {
		optional("Chmod", fs.Chmod(bad, 0755))
		optional("Chown", fs.Chown(bad, "nobody", "nogroup"))
		optional("Chtimes", fs.Chtimes(bad, time.Now()))
	}
	if ss, ok := s.(SupportSymlink); ok {
		optional("Symlink", ss.Symlink("x/x.txt", bad))
		_, err = ss.Readlink(bad)
		optional("Readlink", err)
	}
}

func testFileSystem(t *testing.T, s ObjectStorage) {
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
		if err := s.Put(ctx, key, bytes.NewReader([]byte{'a', 'b'})); err != nil {
			t.Fatalf("PUT object `%s` failed: %q", key, err)
		}
	}
	if o, err := s.Head(ctx, "x/"); err != nil {
		t.Fatalf("Head x/: %s", err)
	} else if f, ok := o.(File); !ok {
		t.Fatalf("Head should return File")
	} else if !f.IsDir() {
		t.Fatalf("x/ should be a dir")
	}
	testUnsafeKeys(t, s)
	// cleanup
	defer func() {
		// delete reversely, directory only can be deleted when it's empty
		objs, err := listAll(ctx, s, "", "", 100, true)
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
	objs, err := listAll(ctx, s, "x/", "", 100, true)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys := []string{"x/", "x/x.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}
	// a marker before the prefix should not hide the directory itself
	for _, marker := range []string{"a", "x"} {
		objs, err = listAll(ctx, s, "x/", marker, 100, true)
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
		var paged []Object
		for marker, more := start, true; more; {
			var page []Object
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

	objs, err = listAll(ctx, s, "x", "", 100, true)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys = []string{"x/", "x/x.txt", "xy.txt", "xyz/", "xyz/xyz.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}

	if ss, ok := s.(FileSystem); ok {
		for _, mode := range []uint32{0022, 0122, 0422} {
			t.Logf("test mode %o", os.FileMode(mode))
			err := ss.Chmod("x/", os.FileMode(mode))
			if err != nil {
				t.Fatalf("chmod %ofailed: %s", mode, err)
			}

			objs, err = listAll(ctx, s, "x", "", 100, true)
			if chmodErr := ss.Chmod("x/", os.FileMode(0777)); chmodErr != nil {
				t.Fatalf("chmod %o failed: %s", mode, chmodErr)
			}
			expectSuccess := false
			if _, ok := ss.(*nfsStore); ok {
				expectSuccess = true
			}
			if _, ok := ss.(*cifsStore); ok {
				expectSuccess = true
			}
			if mode == 0422 && strings.HasPrefix(s.String(), "gluster://") {
				expectSuccess = true
			}
			if strings.HasPrefix(s.String(), "file://") && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				expectSuccess = true
			}
			if expectSuccess {
				if err != nil {
					t.Fatalf("list failed: %s mode %o", err, mode)
				}
				expectedKeys = []string{"x/", "x/x.txt", "xy.txt", "xyz/", "xyz/xyz.txt"}
				if err = testKeysEqual(objs, expectedKeys); err != nil {
					t.Fatalf("testKeysEqual fail: %s mode %o", err, mode)
				}
			} else if mode == 0422 && strings.HasPrefix(s.String(), "sftp://") {
				// OpenSSH sftp-server omits entries it cannot lstat on a non-searchable dir without returning an error.
				if err != nil {
					t.Fatalf("list failed: %s mode %o", err, mode)
				}
				expectedKeys = []string{"x/", "xy.txt", "xyz/", "xyz/xyz.txt"}
				if err = testKeysEqual(objs, expectedKeys); err != nil {
					t.Fatalf("testKeysEqual fail: %s mode %o", err, mode)
				}
			} else if err == nil {
				t.Fatalf("expected list error with mode %o, got nil", mode)
			}
		}
	}

	objs, err = listAll(ctx, s, "xy", "", 100, true)
	if err != nil {
		t.Fatalf("list failed: %s", err)
	}
	expectedKeys = []string{"xy.txt", "xyz/", "xyz/xyz.txt"}
	if err = testKeysEqual(objs, expectedKeys); err != nil {
		t.Fatalf("testKeysEqual fail: %s", err)
	}

	if ss, ok := s.(SupportSymlink); ok {
		// a< a- < a/ < a0    <    b< b- < b/ < b0
		_ = s.Put(ctx, "a-", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "a0", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "b-", bytes.NewReader([]byte{}))
		_ = s.Put(ctx, "b0", bytes.NewReader(make([]byte, 10)))
		_ = s.Put(ctx, "xyz/ol1/p.txt", bytes.NewReader([]byte{}))

		err = ss.Symlink("../b0", "bb/b1")
		if err != nil {
			t.Fatalf("symlink: %s", err)
		}
		if target, err := ss.Readlink("bb/b1"); err != nil {
			t.Fatalf("readlink: %s", err)
		} else if target != "../b0" {
			t.Fatalf("target should be ../b0, but got %s", target)
		}
		if fi, err := s.Head(ctx, "bb/b1"); err != nil || !fi.IsSymlink() || fi.Size() != 10 {
			t.Fatalf("haed of symlink: err=%s, size=%d isSymlink=%v", err, fi.Size(), fi.IsSymlink())
		}
		err = ss.Symlink("../notExist", "bb/brokenLink")
		if err != nil {
			t.Fatalf("symlink: %s", err)
		}
		if _, err := s.Head(ctx, "bb/brokenLink"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("head broken symlink: err=%s, should be os.ErrNotExist", err)
		}
		_ = s.Delete(ctx, "bb/brokenLink")
		if err = ss.Symlink("xyz/ol1/", "a"); err != nil {
			t.Fatalf("symlink: a: %s", err)
		}
		_ = ss.Symlink("xyz/notExist/", "b")

		objs, err = listAll(ctx, s, "", "", 100, true)
		if err != nil {
			t.Fatalf("listall failed: %s", err)
		}
		expectedKeys = []string{"", "a-", "a/", "a/p.txt", "a0", "b", "b-", "b0", "bb/", "bb/b1", "x/", "x/x.txt", "xy.txt", "xyz/", "xyz/ol1/", "xyz/ol1/p.txt", "xyz/xyz.txt"}
		if err = testKeysEqual(objs, expectedKeys); err != nil {
			t.Fatalf("testKeysEqual fail: %s", err)
		}
		if objs[2].Size() != 0 {
			t.Fatalf("size of target(dir) should be 0")
		}
		if objs[9].Size() != 10 {
			t.Fatalf("size of target(file) should be 10")
		}

		// test don't follow symlink
		if _, ok := s.(*hdfsclient); !ok {
			objs, err = listAll(ctx, s, "", "", 100, false)
			expectedKeys = []string{"", "a", "a-", "a0", "b", "b-", "b0", "bb/", "bb/b1", "x/", "x/x.txt", "xy.txt", "xyz/", "xyz/ol1/", "xyz/ol1/p.txt", "xyz/xyz.txt"}
			if err = testKeysEqual(objs, expectedKeys); err != nil {
				t.Fatalf("testKeysEqual fail: %s", err)
			}
		}
	}

	// put a file with very long name
	longName := strings.Repeat("a", 255)
	if err := s.Put(ctx, "dir/"+longName, bytes.NewReader([]byte{0})); err != nil {
		t.Fatalf("PUT a file with long name `%s` failed: %q", longName, err)
	}
}
