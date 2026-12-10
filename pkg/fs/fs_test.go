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
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/acl"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/vfs"
)

// mutate_test_job_number: 5
func TestFileStat(t *testing.T) {
	attr := meta.Attr{
		Typ:   meta.TypeDirectory,
		Mode:  07740,
		Atime: 1,
		Mtime: 2,
	}
	st := AttrToFileInfo(2, &attr)
	if st.Inode() != 2 {
		t.Fatalf("inode should be 2")
	}
	if !st.IsDir() {
		t.Fatalf("should be a dir")
	}
	mode := st.Mode()
	if mode&os.ModeSticky == 0 {
		t.Fatalf("sticky bit should be set")
	}
	if mode&os.ModeSetuid == 0 {
		t.Fatalf("suid should be set")
	}
	if mode&os.ModeSetgid == 0 {
		t.Fatalf("sgid should be set")
	}
	if st.ModTime().Unix() != 2 {
		t.Fatalf("unixtimestamp : %d", st.ModTime().Unix())
	}
	if st.Sys() != &attr {
		t.Fatalf("sys should be meta attr")
	}
	attr.Typ = meta.TypeSymlink
	if !st.IsSymlink() {
		t.Fatalf("should be a symlink")
	}
}

// nolint:errcheck
func TestFileSystem(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(1, 1, []uint32{2})
	if total, avail := fs.StatFS(ctx); total != 1<<30 || avail != (1<<30) {
		t.Fatalf("statfs: %d %d", total, avail)
	}
	if e := fs.Access(ctx, "/", 7); e != 0 {
		t.Fatalf("access /: %s", e)
	}
	f, err := fs.Create(ctx, "/hello", 0666, 022)
	if err != 0 {
		t.Fatalf("create /hello: %s", err)
	}
	if f.Name() != "/hello" {
		t.Fatalf("name: %s", f.Name())
	}
	_ = f.Close(ctx)
	f, err = fs.Open(ctx, "/hello", meta.MODE_MASK_R|meta.MODE_MASK_W)
	if err != 0 {
		t.Fatalf("open %s", err)
	}
	if fi, err := f.Stat(); err != nil || fi.Mode() != 0644 {
		t.Fatalf("stat: %s %+v", err, fi)
	}
	if n, err := f.Pwrite(ctx, []byte("x"), -1); n != 0 || err != syscall.EINVAL {
		t.Fatalf("pwrite at -1: got (%d, %s), want (0, EINVAL)", n, err)
	}
	const limit = int64(meta.ChunkSize) << 31
	for _, off := range []int64{limit - 1, limit} {
		if n, err := f.Pwrite(ctx, []byte("x"), off); n != 0 || err != syscall.EFBIG {
			t.Fatalf("pwrite at %d: got (%d, %s), want (0, EFBIG)", off, n, err)
		}
	}
	if n, err := f.Write(ctx, []byte("world")); err != 0 || n != 5 {
		t.Fatalf("write 5 bytes: %d %s", n, err)
	}
	if err := f.Fsync(ctx); err != 0 {
		t.Fatalf("fsync: %s", err)
	}
	var buf = make([]byte, 10)
	if n, err := f.Pread(ctx, buf, 2); err != nil || n != 3 || string(buf[:n]) != "rld" {
		t.Fatalf("pread(2): %d %s %s", n, err, string(buf[:n]))
	}
	if n, err := f.Seek(ctx, -3, io.SeekEnd); err != nil || n != 2 {
		t.Fatalf("seek 3 bytes before end: %d %s", n, err)
	}
	if n, err := f.Write(ctx, []byte("t")); err != 0 || n != 1 {
		t.Fatalf("write 1 bytes: %d %s", n, err)
	}
	if n, err := f.Seek(ctx, -2, io.SeekCurrent); err != nil || n != 1 {
		t.Fatalf("seek 2 bytes before current: %d %s", n, err)
	}
	if n, err := f.Read(ctx, buf); err != nil || n != 4 || string(buf[:n]) != "otld" {
		t.Fatalf("read(): %d %s %s", n, err, string(buf[:n]))
	}
	if n, err := f.Read(ctx, buf); err != io.EOF || n != 0 {
		t.Fatalf("read(): %d %s %s", n, err, string(buf[:n]))
	}
	if n, err := f.Pwrite(ctx, []byte("t"), 1); err != 0 || n != 1 {
		t.Fatalf("write 1 bytes: %d %s", n, err)
	}
	if e := f.Flush(ctx); e != 0 {
		t.Fatalf("flush /hello: %s", e)
	}

	if e := f.Chmod(ctx, 0640); e != 0 {
		t.Fatalf("chown: %s", e)
	}
	if e := f.Chown(ctx, 1, 2); e != 0 {
		t.Fatalf("chown: %s", e)
	}
	if e := f.Utime(ctx, 1, 2); e != 0 {
		t.Fatalf("utime: %s", e)
	}
	if s, e := f.Summary(ctx, true, true); e != 0 || s.Dirs != 0 || s.Files != 1 || s.Length != 5 || s.Size != 4<<10 {
		t.Fatalf("summary: %s %+v", e, s)
	}
	if e := f.Close(ctx); e != 0 {
		t.Fatalf("close /hello: %s", e)
	}
	if fi, err := fs.Stat(ctx, "/hello"); err != 0 {
		t.Fatalf("stat /hello: %s", err)
	} else if fi.Mode() != 0640 || fi.Uid() != 1 || fi.Gid() != 2 || fi.Atime() != 1 || fi.Mtime() != 2 {
		t.Fatalf("stat /hello: %+v", fi)
	}
	f, err = fs.Open(ctx, "/hello", meta.MODE_MASK_W)
	if err != 0 {
		t.Fatalf("open /hello: %s", err)
	}
	if _, e := f.Pwrite(ctx, []byte("!"), 5); e != 0 {
		t.Fatalf("pwrite /hello: %s", e)
	}
	if e := fs.Truncate(ctx, "/hello", 2); e != 0 {
		t.Fatalf("truncate /hello: %s", e)
	}
	if e := f.Close(ctx); e != 0 {
		t.Fatalf("close /hello after truncate: %s", e)
	}
	if fi, e := fs.Stat(ctx, "/hello"); e != 0 {
		t.Fatalf("stat /hello: %s", e)
	} else if fi.Size() != 2 {
		t.Fatalf("size after truncate and close: got %d, want 2", fi.Size())
	}
	if n, e := fs.CopyFileRange(ctx, "/hello", 0, "/hello", 5, 5); e != 0 || n != 2 {
		t.Fatalf("copyfilerange: %s %d", e, n)
	}

	if e := fs.SetXattr(ctx, "/hello", "k", []byte("value"), 0); e != 0 {
		t.Fatalf("setxattr /hello: %s", e)
	}
	if v, e := fs.GetXattr(ctx, "/hello", "k"); e != 0 || string(v) != "value" {
		t.Fatalf("getxattr /hello: %s %s", e, string(v))
	}
	if names, e := fs.ListXattr(ctx, "/hello"); e != 0 || string(names) != "k\x00" {
		t.Fatalf("listxattr /hello: %s %+v", e, names)
	}
	if e := fs.RemoveXattr(ctx, "/hello", "k"); e != 0 {
		t.Fatalf("removexattr /hello: %s", e)
	}

	if e := fs.Symlink(ctx, "hello", "/sym"); e != 0 {
		t.Fatalf("symlink: %s", e)
	}
	if target, e := fs.Readlink(ctx, "/sym"); e != 0 || string(target) != "hello" {
		t.Fatalf("readlink: %s", string(target))
	}
	if fi, err := fs.Stat(ctx, "/sym"); err != 0 || fi.name != "sym" || fi.IsSymlink() {
		t.Fatalf("stat symlink: %s %+v", err, fi)
	}
	if fi, err := fs.Lstat(ctx, "/sym"); err != 0 || fi.name != "sym" || !fi.IsSymlink() {
		t.Fatalf("lstat symlink: %s %+v", err, fi)
	}
	if err := fs.Delete(ctx, "/sym"); err != 0 {
		t.Fatalf("delete /sym: %s", err)
	}

	if _, e := fs.Open(meta.NewContext(2, 2, []uint32{3}), "/hello", meta.MODE_MASK_W); e == 0 || e != syscall.EACCES {
		t.Fatalf("open without permission: %s", e)
	}

	if err := fs.Mkdir(ctx, "/d", 0777, 022); err != 0 {
		t.Fatalf("mkdir /d: %s", err)
	}
	d, e := fs.Open(ctx, "/", 0)
	if e != 0 {
		t.Fatalf("open /: %s", e)
	}
	defer d.Close(ctx)
	if fis, e := d.Readdir(ctx, 0); e != 0 || len(fis) != 2 {
		t.Fatalf("readdir /: %s, %d entries", e, len(fis))
	} else {
		sort.Slice(fis, func(i, j int) bool { return fis[i].Name() < fis[j].Name() })
		if fis[0].Name() != "d" || fis[1].Name() != "hello" {
			t.Fatalf("readdir names: %+v", fis)
		}
	}
	if es, e := d.ReaddirPlus(ctx, 0); e != 0 || len(es) != 2 {
		t.Fatalf("readdirplus: %s, %d entries", e, len(es))
	} else {
		sort.Slice(es, func(i, j int) bool { return es[i].Inode < es[j].Inode })
		if string(es[0].Name) != "hello" || string(es[1].Name) != "d" {
			t.Fatalf("readdirplus names: %+v", es)
		}
	}
	if e := fs.Rename(ctx, "/hello", "/d/f", 0); e != 0 {
		t.Fatalf("rename: %s", e)
	}
	if _, err := d.Seek(ctx, 0, io.SeekStart); err != nil {
		t.Fatalf("seek /: %s", err)
	}
	if fis, e := d.Readdir(ctx, 0); e != 0 || len(fis) != 1 || fis[0].Name() != "d" {
		t.Fatalf("readdir after seek: %s, %+v", e, fis)
	}
	if es, e := d.ReaddirPlus(ctx, 0); e != 0 || len(es) != 1 || string(es[0].Name) != "d" {
		t.Fatalf("readdirplus after seek: %s, %+v", e, es)
	}
	if e := fs.Symlink(ctx, "d", "/sd"); e != 0 {
		t.Fatalf("symlink: %s", e)
	}
	if fi, e := fs.Stat(ctx, "/sd/f"); e != 0 || fi.name != "f" {
		t.Fatalf("follow symlink: %s %+v", e, fi)
	}

	if s, e := d.Summary(ctx, true, true); e != 0 || s.Dirs != 2 || s.Files != 2 || s.Length != 7 || s.Size != 16<<10 {
		t.Fatalf("summary: %s %+v", e, s)
	}
	if q, e := d.GetQuota(ctx); e != nil || q.MaxInodes != 0 || q.MaxSpace != (1<<30) {
		t.Fatalf("quota: %s %+v", e, q)
	}
	if e := fs.Delete(ctx, "/d"); e == 0 || !IsNotEmpty(e) {
		t.Fatalf("rmdir: %s", e)
	}
	if err := fs.Delete(ctx, "/d/f"); err != 0 {
		t.Fatalf("delete /d/f: %s", err)
	}
	if err := fs.Delete(ctx, "/d/f"); err == 0 || !IsNotExist(err) {
		t.Fatalf("delete /d/f: %s", err)
	}
	if e := fs.Rmr(ctx, "/d", false, meta.RmrDefaultThreads); e != 0 {
		t.Fatalf("delete /d -r: %s", e)
	}

	time.Sleep(time.Second * 2)
	if e := fs.Flush(); e != nil {
		t.Fatalf("flush : %s", e)
	}
	if e := fs.Close(); e != nil {
		t.Fatalf("close: %s", e)
	}
	if e := fs.Close(); e != nil {
		t.Fatalf("close: %s", e)
	}

	// path with trailing /
	if err := fs.Mkdir(ctx, "/ddd/", 0777, 000); err != 0 {
		t.Fatalf("mkdir /ddd/: %s", err)
	}
	if _, err := fs.Create(ctx, "/ddd/ddd", 0777, 000); err != 0 {
		t.Fatalf("create /ddd/ddd: %s", err)
	}
	if _, err := fs.Create(ctx, "/ddd/fff/", 0777, 000); err != syscall.EISDIR {
		t.Fatalf("create /ddd/fff/: %s", err)
	}
	if err := fs.Delete(ctx, "/ddd/"); err != syscall.ENOTEMPTY {
		t.Fatalf("delete /ddd/: %s", err)
	}
	if err := fs.Rename(ctx, "/ddd/", "/ttt/", 0); err != 0 {
		t.Fatalf("delete /ddd/: %s", err)
	}
	if err := fs.Rmr(ctx, "/ttt/", false, meta.RmrDefaultThreads); err != 0 {
		t.Fatalf("rmr /ttt/: %s", err)
	}
	if _, err := fs.Stat(ctx, "/ttt/"); err != syscall.ENOENT {
		t.Fatalf("stat /ttt/: %s", err)
	}
}

type readdirTestMeta struct{ meta.Meta }

func (readdirTestMeta) Readdir(_ meta.Context, _ Ino, _ uint8, entries *[]*meta.Entry) syscall.Errno {
	*entries = []*meta.Entry{
		{Name: []byte("."), Attr: &Attr{Typ: meta.TypeDirectory}},
		{Name: []byte(".."), Attr: &Attr{Typ: meta.TypeDirectory}},
		{Name: []byte("b"), Attr: &Attr{Typ: meta.TypeFile}},
		{Name: []byte("a"), Attr: &Attr{Typ: meta.TypeFile}},
	}
	return 0
}

func TestReaddirSortDir(t *testing.T) {
	fs := createTestFS(t)
	fs.conf.Meta.SortDir = true
	fs.m = readdirTestMeta{fs.m}
	ctx := meta.Background()
	d, err := fs.Open(ctx, "/", 0)
	if err != 0 {
		t.Fatal(err)
	}
	defer d.Close(ctx)

	entries, err := d.Readdir(ctx, 0)
	if err != 0 {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("Readdir returned %d entries, want 2", len(entries))
	}
	if first, second := entries[0].Name(), entries[1].Name(); first != "a" || second != "b" {
		t.Fatalf("Readdir returned [%q %q], want [a b]", first, second)
	}
}

func TestCopyFileRangeFlushesBufferedWrites(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(1, 1, []uint32{2})
	for _, file := range []struct{ path, data string }{
		{"/src", "SRC"},
		{"/dst", "abcde"},
	} {
		f, err := fs.Create(ctx, file.path, 0644, 0)
		if err != 0 {
			t.Fatalf("create %s: %s", file.path, err)
		}
		t.Cleanup(func() { _ = f.Close(ctx) })
		if n, err := f.Write(ctx, []byte(file.data)); n != len(file.data) || err != 0 {
			t.Fatalf("write %s: %d, %s", file.path, n, err)
		}
	}

	if n, err := fs.CopyFileRange(ctx, "/src", 0, "/dst", 1, 3); n != 3 || err != 0 {
		t.Fatalf("copy: got %d, %s, want 3 bytes and success", n, err)
	}
	dst, err := fs.Open(ctx, "/dst", meta.MODE_MASK_R)
	if err != 0 {
		t.Fatalf("open /dst: %s", err)
	}
	t.Cleanup(func() { _ = dst.Close(ctx) })
	want := "aSRCe"
	buf := make([]byte, len(want))
	if n, err := dst.Read(ctx, buf); n != len(buf) || err != nil || string(buf) != want {
		t.Fatalf("read /dst: got %q (%d bytes), %v, want %q", buf, n, err, want)
	}
}

func TestHandleQuota(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(1, 0, []uint32{0})
	if e := fs.Mkdir(ctx, "/d", 0777, 0); e != 0 {
		t.Fatalf("mkdir /d: %s", e)
	}

	cases := []struct {
		key, getKey, listKey string
		capacity, inodes     uint64
	}{
		{"/d", "/d", "/d", 1 << 30, 50},
		{"uid:1000", "1000", "uid:1000", 1 << 30, 100},
		{"gid:2000", "2000", "gid:2000", 2 << 30, 200},
	}
	for _, c := range cases {
		if _, e := fs.HandleQuota(ctx, c.key, meta.QuotaSet, c.capacity, c.inodes, false, false, false); e != 0 {
			t.Fatalf("set quota %s: %s", c.key, e)
		}
	}
	expect := func(qs map[string]*meta.Quota, key string, capacity, inodes uint64) {
		t.Helper()
		q := qs[key]
		if q == nil {
			t.Fatalf("quota %s not found in %v", key, qs)
		}
		if q.MaxSpace != int64(capacity) || q.MaxInodes != int64(inodes) {
			t.Fatalf("quota %s: %+v", key, q)
		}
	}
	for _, c := range cases {
		qs, e := fs.HandleQuota(ctx, c.key, meta.QuotaGet, 0, 0, false, false, false)
		if e != 0 {
			t.Fatalf("get quota %s: %s", c.key, e)
		}
		expect(qs, c.getKey, c.capacity, c.inodes)
	}
	qs, e := fs.HandleQuota(ctx, "", meta.QuotaList, 0, 0, false, false, false)
	if e != 0 || len(qs) != len(cases) {
		t.Fatalf("list quota: %s %v", e, qs)
	}
	for _, c := range cases {
		expect(qs, c.listKey, c.capacity, c.inodes)
	}

	for _, c := range cases {
		if _, e := fs.HandleQuota(ctx, c.key, meta.QuotaDel, 0, 0, false, false, false); e != 0 {
			t.Fatalf("delete quota %s: %s", c.key, e)
		}
		qs, e := fs.HandleQuota(ctx, c.key, meta.QuotaGet, 0, 0, false, false, false)
		if e != 0 {
			t.Fatalf("get quota %s after delete: %s", c.key, e)
		}
		// user/group quotas keep their usage and only drop the limits
		if q := qs[c.getKey]; q != nil && (q.MaxSpace != -1 || q.MaxInodes != -1) {
			t.Fatalf("quota %s after delete: %+v", c.key, q)
		}
	}
	if qs, e := fs.HandleQuota(ctx, "", meta.QuotaList, 0, 0, false, false, false); e != 0 || len(qs) != 0 {
		t.Fatalf("list quota after delete: %s %v", e, qs)
	}
}

func TestBatchDeleteEntries(t *testing.T) {
	jfs := createTestFS(t)
	ctx := meta.NewContext(1, 1, []uint32{2})

	if err := jfs.MkdirAll(ctx, "/batch/dir", 0777, 022); err != 0 {
		t.Fatalf("mkdir /batch/dir: %s", err)
	}
	for _, p := range []string{"/batch/dir/file1", "/batch/dir/file2"} {
		f, err := jfs.Create(ctx, p, 0666, 022)
		if err != 0 {
			t.Fatalf("create %s: %s", p, err)
		}
		if err := f.Close(ctx); err != 0 {
			t.Fatalf("close %s: %s", p, err)
		}
	}
	if err := jfs.Mkdir(ctx, "/batch/dir/subdir", 0777, 022); err != 0 {
		t.Fatalf("mkdir /batch/dir/subdir: %s", err)
	}
	if err := jfs.Symlink(ctx, "missing-target", "/batch/dir/link"); err != 0 {
		t.Fatalf("symlink: %s", err)
	}

	err := jfs.BatchDeleteEntries(ctx, "/batch/dir", []string{
		"/batch/dir/file1",
		"/batch/dir/missing",
		"/batch/dir/subdir",
		"/batch/dir/link",
	})
	if err != 0 {
		t.Fatalf("batch delete: %s", err)
	}
	if _, err := jfs.Stat(ctx, "/batch/dir/file1"); err != syscall.ENOENT {
		t.Fatalf("file1 should be deleted: %s", err)
	}
	if _, err := jfs.Lstat(ctx, "/batch/dir/link"); err != syscall.ENOENT {
		t.Fatalf("symlink should be deleted: %s", err)
	}
	if _, err := jfs.Stat(ctx, "/batch/dir/file2"); err != 0 {
		t.Fatalf("file2 should remain: %s", err)
	}
	if fi, err := jfs.Stat(ctx, "/batch/dir/subdir"); err != 0 || !fi.IsDir() {
		t.Fatalf("subdir should remain: %s %+v", err, fi)
	}
}

func TestBatchDeleteEntriesChecksParentWriteAndSearchPermission(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode uint16
	}{
		{name: "no-write", mode: 0555},
		{name: "no-search", mode: 0222},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jfs := createTestFS(t)
			ctx := meta.NewContext(1, 1, []uint32{2})
			parent := "/protected-" + tc.name
			if err := jfs.Mkdir(ctx, parent, tc.mode, 000); err != 0 {
				t.Fatalf("mkdir %s: %s", parent, err)
			}

			userCtx := meta.NewContext(2, 2, []uint32{3})
			err := jfs.BatchDeleteEntries(userCtx, parent, []string{parent + "/missing"})
			if err != syscall.EACCES {
				t.Fatalf("batch delete without parent write and search permission: %s", err)
			}
		})
	}
}

func TestResolveRelativeSymlinkAfterRedirection(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(1, 1, []uint32{2})

	for _, dir := range []string{"/a", "/x/y", "/x/z"} {
		if err := fs.MkdirAll(ctx, dir, 0777, 022); err != 0 {
			t.Fatalf("mkdir %s: %s", dir, err)
		}
	}

	f, err := fs.Create(ctx, "/x/z/file", 0666, 022)
	if err != 0 {
		t.Fatalf("create target file: %s", err)
	}
	if err := f.Close(ctx); err != 0 {
		t.Fatalf("close target file: %s", err)
	}

	if err := fs.Symlink(ctx, "../x/y", "/a/link1"); err != 0 {
		t.Fatalf("symlink /a/link1: %s", err)
	}
	if err := fs.Symlink(ctx, "../z", "/x/y/link2"); err != 0 {
		t.Fatalf("symlink /x/y/link2: %s", err)
	}

	if fi, err := fs.Stat(ctx, "/a/link1/link2/file"); err != 0 {
		t.Fatalf("stat nested relative symlink path: %s", err)
	} else if fi.name != "file" {
		t.Fatalf("unexpected final name: %+v", fi)
	}
	if err := fs.Close(); err != nil {
		t.Fatalf("close: %s", err)
	}
}

func TestResolveDotDot(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.Background()
	if err := fs.MkdirAll(ctx, "/x/y", 0777, 0); err != 0 {
		t.Fatal(err)
	}
	for _, p := range []string{"/f", "/x/f", "/victim"} {
		f, err := fs.Create(ctx, p, 0666, 0)
		if err != 0 {
			t.Fatal(err)
		}
		_ = f.Close(ctx)
	}
	for link, target := range map[string]string{
		"/ln": "x/y", "/chain": "ln", "/target": "ln/../f", "/loop": "loop",
	} {
		if err := fs.Symlink(ctx, target, link); err != 0 {
			t.Fatal(err)
		}
	}
	want, err := fs.Stat(ctx, "/x/f")
	if err != 0 {
		t.Fatal(err)
	}
	for _, fast := range []bool{false, true} {
		fs.conf.FastResolve = fast
		for _, tc := range []struct {
			path string
			err  syscall.Errno
		}{
			{"/f/..", syscall.ENOTDIR},
			{"/missing/..", syscall.ENOENT},
			{"/ln/../f", 0},
			{"ln/../f", 0},
			{"../x/f", 0},
			{"/chain/../f", 0},
			{"/target", 0},
			{"/ln/../../ln/../f", 0},
			{"/f/", syscall.ENOTDIR},
			{"/loop", syscall.ELOOP},
		} {
			fi, err := fs.Stat(ctx, tc.path)
			if err != tc.err {
				t.Errorf("Stat(%q), fast=%v: got %s, want %s", tc.path, fast, err, tc.err)
			} else if err == 0 && fi.Inode() != want.Inode() {
				t.Errorf("Stat(%q), fast=%v: got inode %d, want %d", tc.path, fast, fi.Inode(), want.Inode())
			}
		}
		if fi, err := fs.Lstat(ctx, "/chain/../f"); err != 0 || fi.Inode() != want.Inode() {
			t.Errorf("Lstat intermediate symlink chain: %v, %s", fi, err)
		}
		if fi, err := fs.Lstat(ctx, "/chain"); err != 0 || !fi.IsSymlink() {
			t.Errorf("Lstat final symlink: %v, %s", fi, err)
		}
	}
	if err := fs.Delete(ctx, "/f/../victim"); err != syscall.ENOTDIR {
		t.Errorf("Delete through file: %s", err)
	}
	if _, err := fs.Stat(ctx, "/victim"); err != 0 {
		t.Errorf("victim should remain: %s", err)
	}
	if err := fs.MkdirAll(ctx, "/f/../z", 0777, 0); err != syscall.ENOTDIR {
		t.Errorf("MkdirAll through file: %s", err)
	}
	if _, err := fs.Stat(ctx, "/z"); err != syscall.ENOENT {
		t.Errorf("z should not exist: %s", err)
	}
	if err := fs.MkdirAll(ctx, "/g/..", 0777, 0); err != 0 {
		t.Fatal(err)
	}
	if _, err := fs.Stat(ctx, "/g"); err != 0 {
		t.Errorf("MkdirAll should create g: %s", err)
	}
	if f, err := fs.Create(ctx, "/ln/../new", 0666, 0); err != 0 {
		t.Fatal(err)
	} else {
		_ = f.Close(ctx)
	}
	if _, err := fs.Stat(ctx, "/x/new"); err != 0 {
		t.Errorf("Create should follow symlink before ..: %s", err)
	}
	if err := fs.Rename(ctx, "/x/y", "/g/y", 0); err != 0 {
		t.Fatal(err)
	}
	if _, err := fs.Stat(ctx, "/g/y/../new"); err != syscall.ENOENT {
		t.Errorf(".. should not hit stale dentry cache after rename: %s", err)
	}
	if err := fs.Symlink(ctx, ".", "/g/self"); err != 0 {
		t.Fatal(err)
	}
	gInfo, err := fs.Stat(ctx, "/g")
	if err != 0 {
		t.Fatal(err)
	}
	if fi, err := fs.Stat(ctx, "/g/self"); err != 0 || fi.Inode() != gInfo.Inode() || !fi.IsDir() {
		t.Errorf("Stat symlink to .: %+v, %s", fi, err)
	}
	if err := fs.Mkdir(ctx, "/g/self/new", 0777, 0); err != 0 {
		t.Errorf("Mkdir through symlink to .: %s", err)
	}
	if err := fs.Symlink(ctx, "..", "/g/root-link"); err != 0 {
		t.Fatal(err)
	}
	if fi, err := fs.Stat(ctx, "/g/root-link"); err != 0 || fi.Inode() != meta.RootInode || fi.Name() != "root-link" {
		t.Errorf("Stat symlink to root: %+v, %s", fi, err)
	}
}

func TestResolveSubdir(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.Background()
	for _, p := range []string{"/data/a/b", "/data_wrong", "/other", "/outside"} {
		if err := fs.MkdirAll(ctx, p, 0777, 0); err != 0 {
			t.Fatal(err)
		}
	}
	fs.conf.Mountpoint = "/mnt/jfs"
	for link, target := range map[string]string{
		"/data/ln": "a/b", "/data/abs": "/mnt/jfs/data/a/b",
		"/data/out": "../outside", "/data/absout": "/mnt/jfs/outside",
	} {
		if err := fs.Symlink(ctx, target, link); err != 0 {
			t.Fatal(err)
		}
	}
	want, err := fs.Stat(ctx, "/data/a")
	if err != 0 {
		t.Fatal(err)
	}
	fs.subdirPrefixes = []string{"/data", "/other"}
	for _, fast := range []bool{false, true} {
		fs.conf.FastResolve = fast
		for _, p := range []string{"/data/a/b/..", "/data/ln/..", "/data/abs/.."} {
			if fi, err := fs.Stat(ctx, p); err != 0 || fi.Inode() != want.Inode() {
				t.Errorf("Stat(%q), fast=%v: %v, %s", p, fast, fi, err)
			}
		}
		for _, p := range []string{"/", "/data_wrong", "/data/..", "/data/../outside", "/data/out", "/data/absout", "/data/out/../data"} {
			if _, err := fs.Stat(ctx, p); err != syscall.EACCES {
				t.Errorf("Stat(%q), fast=%v: got %s, want EACCES", p, fast, err)
			}
		}
		if _, err := fs.Stat(ctx, "/data/missing/.."); err != syscall.ENOENT {
			t.Errorf("missing component must be looked up: %s", err)
		}
		if _, err := fs.Stat(ctx, "/data/../other"); err != 0 {
			t.Errorf("second allowed subdir: %s", err)
		}
		if fi, err := fs.Lstat(ctx, "/data/out"); err != 0 || !fi.IsSymlink() {
			t.Errorf("Lstat should not follow the final symlink: %v, %s", fi, err)
		}
		if err := fs.Mkdir(ctx, "/data/out/new", 0777, 0); err != syscall.EACCES {
			t.Errorf("Mkdir outside subdir: %s", err)
		}
		if err := fs.Clone(ctx, "/data/..", "/data/copy", false); err != syscall.EACCES {
			t.Errorf("Clone outside subdir: %s", err)
		}
	}
	fs.subdirPrefixes = []string{"/data/a"}
	if _, err := fs.Stat(ctx, "/data/a/b"); err != 0 {
		t.Errorf("should traverse the subdir's ancestors: %s", err)
	}
	if _, err := fs.Stat(ctx, "/data"); err != syscall.EACCES {
		t.Errorf("should not return the subdir's ancestor: %s", err)
	}

	// Stale cached child moved outside subdir by another client must not escape via "..".
	fs.subdirPrefixes = nil
	if err := fs.MkdirAll(ctx, "/data/child", 0777, 0); err != 0 {
		t.Fatal(err)
	}
	f, err := fs.Create(ctx, "/outside/secret", 0666, 0)
	if err != 0 {
		t.Fatal(err)
	}
	_ = f.Close(ctx)
	dataInfo, err := fs.Stat(ctx, "/data")
	if err != 0 {
		t.Fatal(err)
	}
	outsideInfo, err := fs.Stat(ctx, "/outside")
	if err != 0 {
		t.Fatal(err)
	}
	fs.subdirPrefixes = []string{"/data"}
	if _, err := fs.Stat(ctx, "/data/child"); err != 0 {
		t.Fatal(err)
	}
	if err := fs.m.Rename(ctx, dataInfo.Inode(), "child", outsideInfo.Inode(), "child", 0, nil, nil); err != 0 {
		t.Fatal(err)
	}
	if _, err := fs.Stat(ctx, "/data/child/../secret"); err != syscall.ENOENT {
		t.Errorf("stale cached child with .. must not escape subdir: got %s, want ENOENT", err)
	}
}

// Errors that Linux reports before resolving the path or checking permissions.
func TestErrnoOrder(t *testing.T) {
	fs := createTestFS(t)
	fs.rotateAccessLog = 1 << 30 // avoid rotating access log during TempDir cleanup
	root := meta.NewContext(1, 0, []uint32{0})
	other := meta.NewContext(1, 2, []uint32{3})
	if err := fs.Mkdir(root, "/d", 0777, 0); err != 0 {
		t.Fatal(err)
	}
	f, err := fs.Create(root, "/f", 0600, 0)
	if err != 0 {
		t.Fatal(err)
	}
	_ = f.Close(root)

	for _, ctx := range []meta.Context{root, other} {
		f, err := fs.Open(ctx, "/f", 0)
		if err != 0 {
			t.Fatal(err)
		}
		if _, err = f.Readdir(ctx, 0); err != syscall.ENOTDIR {
			t.Errorf("uid %d: Readdir(f): got %s, want ENOTDIR", ctx.Uid(), err)
		}
		if _, err = f.ReaddirPlus(ctx, 0); err != syscall.ENOTDIR {
			t.Errorf("uid %d: ReaddirPlus(f): got %s, want ENOTDIR", ctx.Uid(), err)
		}
		_ = f.Close(ctx)

		for _, link := range []string{"/g", "/g/", "/f/x", "/missing/x"} {
			if err := fs.Symlink(ctx, "", link); err != syscall.ENOENT {
				t.Errorf("uid %d: Symlink(\"\", %s): got %s, want ENOENT", ctx.Uid(), link, err)
			}
		}

		for _, c := range []struct {
			src, dst string
			flags    uint32
		}{
			{"/missing/x", "/g", meta.RenameExchange | meta.RenameNoReplace},
			{"/f", "/d/x", meta.RenameExchange | meta.RenameWhiteout},
			{"/f/", "/g", 1 << 10},
			{"/f", "/d/x", meta.RenameNoReplace | meta.RenameRestore},
		} {
			if err := fs.Rename(ctx, c.src, c.dst, c.flags); err != syscall.EINVAL {
				t.Errorf("uid %d: Rename(%s, %s, %#x): got %s, want EINVAL", ctx.Uid(), c.src, c.dst, c.flags, err)
			}
		}
		if _, err := fs.Stat(root, "/f"); err != 0 {
			t.Fatalf("uid %d: /f should remain: %s", ctx.Uid(), err)
		}
	}
}

func TestLastComponent(t *testing.T) {
	fs := createTestFS(t)
	fs.rotateAccessLog = 1 << 30 // avoid rotating access log during TempDir cleanup
	root := meta.NewContext(1, 0, []uint32{0})
	owner := meta.NewContext(1, 1, []uint32{2})
	other := meta.NewContext(1, 2, []uint32{3})
	for _, d := range []string{"/d/sub", "/e", "/nox/sub", "/now"} {
		if err := fs.MkdirAll(owner, d, 0777, 0); err != 0 {
			t.Fatal(err)
		}
	}
	for _, p := range []string{"/f", "/d/keep", "/d/sub/keep"} {
		f, err := fs.Create(owner, p, 0644, 0)
		if err != 0 {
			t.Fatal(err)
		}
		_ = f.Close(owner)
	}
	for link, target := range map[string]string{
		"/lnd": "d", "/lnf": "f", "/dang": "missing", "/lnlocked": "nox/sub",
	} {
		if err := fs.Symlink(owner, target, link); err != 0 {
			t.Fatal(err)
		}
	}
	for p, mode := range map[string]uint16{"/nox": 0700, "/now": 0555} {
		f, err := fs.Open(owner, p, 0)
		if err != 0 {
			t.Fatal(err)
		}
		if err = f.Chmod(owner, mode); err != 0 {
			t.Fatal(err)
		}
		_ = f.Close(owner)
	}
	var tree func(p string) string
	tree = func(p string) string {
		f, err := fs.Lopen(root, p, 0)
		if err != 0 {
			t.Fatal(err)
		}
		defer f.Close(root)
		es, _ := f.ReaddirPlus(root, 0)
		sort.Slice(es, func(i, j int) bool { return string(es[i].Name) < string(es[j].Name) })
		s := ""
		for _, e := range es {
			name := path.Join(p, string(e.Name))
			s += fmt.Sprintf("%s:%d ", name, e.Inode)
			if e.Attr.Typ == meta.TypeDirectory {
				s += tree(name)
			}
		}
		return s
	}
	before := tree("/")

	type op func(ctx meta.Context) syscall.Errno
	rmr := func(p string) op {
		return func(ctx meta.Context) syscall.Errno { return fs.Rmr(ctx, p, false, meta.RmrDefaultThreads) }
	}
	rmdir := func(p string) op { return func(ctx meta.Context) syscall.Errno { return fs.Rmdir(ctx, p) } }
	del := func(p string) op { return func(ctx meta.Context) syscall.Errno { return fs.Delete(ctx, p) } }
	unlink := func(p string) op { return func(ctx meta.Context) syscall.Errno { return fs.Unlink(ctx, p) } }
	mkdir := func(p string) op { return func(ctx meta.Context) syscall.Errno { return fs.Mkdir(ctx, p, 0777, 0) } }
	mkdirAll := func(p string) op { return func(ctx meta.Context) syscall.Errno { return fs.MkdirAll(ctx, p, 0777, 0) } }
	create := func(p string) op {
		return func(ctx meta.Context) syscall.Errno { _, err := fs.Create(ctx, p, 0644, 0); return err }
	}
	stat := func(p string) op {
		return func(ctx meta.Context) syscall.Errno { _, err := fs.Stat(ctx, p); return err }
	}
	link := func(src, dst string) op {
		return func(ctx meta.Context) syscall.Errno { return fs.Link(ctx, src, dst) }
	}
	symlink := func(dst string) op { return func(ctx meta.Context) syscall.Errno { return fs.Symlink(ctx, "x", dst) } }
	rename := func(src, dst string, flags uint32) op {
		return func(ctx meta.Context) syscall.Errno { return fs.Rename(ctx, src, dst, flags) }
	}
	clone := func(src, dst string) op {
		return func(ctx meta.Context) syscall.Errno { return fs.Clone(ctx, src, dst, false) }
	}

	cases := []struct {
		desc string
		op   op
		want syscall.Errno
	}{
		// empty path
		{`Stat("")`, stat(""), syscall.ENOENT},
		{`Mkdir("")`, mkdir(""), syscall.ENOENT},
		{`MkdirAll("")`, mkdirAll(""), syscall.ENOENT},
		{`Rename(f, "")`, rename("/f", "", 0), syscall.ENOENT},
		{`Rename("", g)`, rename("", "/g", 0), syscall.ENOENT},
		{`Clone(f, "")`, clone("/f", ""), syscall.ENOENT},
		// root
		{`Mkdir(/)`, mkdir("/"), syscall.EEXIST},
		{`MkdirAll(/)`, mkdirAll("/"), 0},
		{`Create(/)`, create("/"), syscall.EEXIST},
		{`Rmdir(/)`, rmdir("/"), syscall.EBUSY},
		{`Delete(/)`, del("/"), syscall.EBUSY},
		{`Rmr(/)`, rmr("/"), syscall.EBUSY},
		{`Unlink(/)`, unlink("/"), syscall.EISDIR},
		{`Rename(/, g)`, rename("/", "/g", 0), syscall.EBUSY},
		{`Rename(f, /)`, rename("/f", "/", 0), syscall.EBUSY},
		{`Clone(/, g)`, clone("/", "/g"), syscall.EINVAL},
		// existing target
		{`MkdirAll(d)`, mkdirAll("/d"), 0},
		{`MkdirAll(lnd)`, mkdirAll("/lnd"), 0},
		{`MkdirAll(f)`, mkdirAll("/f"), syscall.ENOTDIR},
		{`MkdirAll(lnf)`, mkdirAll("/lnf"), syscall.ENOTDIR},
		{`MkdirAll(dang)`, mkdirAll("/dang"), syscall.EEXIST},
		{`MkdirAll0(f, existOK=false)`, func(ctx meta.Context) syscall.Errno {
			return fs.MkdirAll0(ctx, "/f", 0777, 0, false)
		}, syscall.EEXIST},
		// "." and ".."
		{`Rmr(d/.)`, rmr("/d/."), syscall.EINVAL},
		{`Rmr(d/sub/..)`, rmr("/d/sub/.."), syscall.ENOTEMPTY},
		{`Rmr(d/sub/../)`, rmr("/d/sub/../"), syscall.ENOTEMPTY},
		{`Rmdir(d/.)`, rmdir("/d/."), syscall.EINVAL},
		{`Rmdir(d/sub/..)`, rmdir("/d/sub/.."), syscall.ENOTEMPTY},
		{`Delete(d/.)`, del("/d/."), syscall.EINVAL},
		{`Unlink(d/.)`, unlink("/d/."), syscall.EISDIR},
		{`Unlink(d/..)`, unlink("/d/.."), syscall.EISDIR},
		{`Mkdir(d/.)`, mkdir("/d/."), syscall.EEXIST},
		{`Create(d/.)`, create("/d/."), syscall.EEXIST},
		{`Link(f, d/..)`, link("/f", "/d/.."), syscall.EEXIST},
		{`Rename(e/., g)`, rename("/e/.", "/g", 0), syscall.EBUSY},
		{`Rename(d/sub/.., g)`, rename("/d/sub/..", "/g", 0), syscall.EBUSY},
		{`Rename(f, e/.)`, rename("/f", "/e/.", 0), syscall.EBUSY},
		{`Rename(f, e/., NOREPLACE)`, rename("/f", "/e/.", meta.RenameNoReplace), syscall.EEXIST},
		{`Clone(d/.., g)`, clone("/d/..", "/g"), syscall.EINVAL},
		{`Clone(f, e/.)`, clone("/f", "/e/."), syscall.EEXIST},
		// file as parent
		{`Rmr(f/x)`, rmr("/f/x"), syscall.ENOTDIR},
		{`Rmr(f/..)`, rmr("/f/.."), syscall.ENOTDIR},
		{`Rmdir(f/..)`, rmdir("/f/.."), syscall.ENOTDIR},
		{`Mkdir(f/.)`, mkdir("/f/."), syscall.ENOTDIR},
		{`Mkdir(f/..)`, mkdir("/f/.."), syscall.ENOTDIR},
		{`MkdirAll(f/x)`, mkdirAll("/f/x"), syscall.ENOTDIR},
		{`Link(f, f/.)`, link("/f", "/f/."), syscall.ENOTDIR},
		{`Symlink(x, f/.)`, symlink("/f/."), syscall.ENOTDIR},
		{`Create(f/x/)`, create("/f/x/"), syscall.ENOTDIR},
		{`Rename(f, f/x)`, rename("/f", "/f/x", 0), syscall.ENOTDIR},
		{`Rename(f/.., g)`, rename("/f/..", "/g", 0), syscall.ENOTDIR},
		// trailing slash
		{`MkdirAll(f/)`, mkdirAll("/f/"), syscall.ENOTDIR},
		{`MkdirAll(lnd/)`, mkdirAll("/lnd/"), 0},
		{`Rmr(f/)`, rmr("/f/"), syscall.ENOTDIR},
		{`Rmr(lnd/)`, rmr("/lnd/"), syscall.ENOTDIR},
		{`Rename(f/, g)`, rename("/f/", "/g", 0), syscall.ENOTDIR},
		{`Rename(f, g/)`, rename("/f", "/g/", 0), syscall.ENOTDIR},
		{`Rename(lnd/, g)`, rename("/lnd/", "/g", 0), syscall.ENOTDIR},
		{`Rename(lnd, g/)`, rename("/lnd", "/g/", 0), syscall.ENOTDIR},
		{`Rename(f, d/sub/g/)`, rename("/f", "/d/sub/g/", 0), syscall.ENOTDIR},
		{`Rename(missing/, g)`, rename("/missing/", "/g", 0), syscall.ENOENT},
		{`Rename(f, e/, NOREPLACE)`, rename("/f", "/e/", meta.RenameNoReplace), syscall.EEXIST},
		{`Rename(f/, e, EXCHANGE)`, rename("/f/", "/e", meta.RenameExchange), syscall.ENOTDIR},
		{`Rename(e, f/, EXCHANGE)`, rename("/e", "/f/", meta.RenameExchange), syscall.ENOTDIR},
		{`Rename(e, g/, EXCHANGE)`, rename("/e", "/g/", meta.RenameExchange), syscall.ENOENT},
		{`Link(f, g/)`, link("/f", "/g/"), syscall.ENOENT},
		{`Link(f, e/)`, link("/f", "/e/"), syscall.EEXIST},
		{`Symlink(x, g/)`, symlink("/g/"), syscall.ENOENT},
		{`Symlink(x, e/)`, symlink("/e/"), syscall.EEXIST},
		{`Symlink(x, f/)`, symlink("/f/"), syscall.EEXIST},
		{`Symlink(x, dang/)`, symlink("/dang/"), syscall.EEXIST},
		{`Create(g/)`, create("/g/"), syscall.EISDIR},
		{`Create(f/)`, create("/f/"), syscall.EISDIR},
		{`Create(d/)`, create("/d/"), syscall.EISDIR},
		{`Create(missing/x/)`, create("/missing/x/"), syscall.ENOENT},
		{`Clone(f, g/)`, clone("/f", "/g/"), syscall.ENOENT},
		{`Clone(f/, g)`, clone("/f/", "/g"), syscall.ENOTDIR},
		{`Clone(d, e/)`, clone("/d", "/e/"), syscall.EEXIST},
		// an empty symlink target is rejected before the link is resolved
		{`Symlink("", f/.)`, func(ctx meta.Context) syscall.Errno { return fs.Symlink(ctx, "", "/f/.") }, syscall.ENOENT},
		// moving a directory under itself
		{`Rename(d, d/x)`, rename("/d", "/d/x", 0), syscall.EINVAL},
		{`Rename(d, d/sub/x)`, rename("/d", "/d/sub/x", 0), syscall.EINVAL},
		{`Rename(d, lnd/sub/x)`, rename("/d", "/lnd/sub/x", 0), syscall.EPERM},
		{`Rename(d, d/sub/../x)`, rename("/d", "/d/sub/../x", 0), syscall.EINVAL},
		{`Rename(d, d/sub, EXCHANGE)`, rename("/d", "/d/sub", meta.RenameExchange), syscall.EINVAL},
	}
	for _, ctx := range []meta.Context{root, owner} {
		for _, c := range cases {
			if got := c.op(ctx); got != c.want {
				t.Errorf("uid %d: %s: got %s, want %s", ctx.Uid(), c.desc, got, c.want)
			}
			if after := tree("/"); after != before {
				t.Fatalf("uid %d: %s changed the tree:\n%s\n%s", ctx.Uid(), c.desc, before, after)
			}
		}
	}

	// search permission on the parent comes first, write permission after the last component
	for _, c := range []struct {
		desc string
		op   op
		want syscall.Errno
	}{
		{`Mkdir(nox/.)`, mkdir("/nox/."), syscall.EACCES},
		{`Mkdir(nox/..)`, mkdir("/nox/.."), syscall.EACCES},
		{`Rmdir(nox/.)`, rmdir("/nox/."), syscall.EACCES},
		{`Rmr(nox/.)`, rmr("/nox/."), syscall.EACCES},
		{`Unlink(nox/.)`, unlink("/nox/."), syscall.EACCES},
		{`Rename(nox/., g)`, rename("/nox/.", "/g", 0), syscall.EACCES},
		{`Create(nox/x/)`, create("/nox/x/"), syscall.EACCES},
		{`Mkdir(now/.)`, mkdir("/now/."), syscall.EEXIST},
		{`Rmdir(now/.)`, rmdir("/now/."), syscall.EINVAL},
		{`Mkdir(now/new)`, mkdir("/now/new"), syscall.EACCES},
		{`MkdirAll(lnlocked)`, mkdirAll("/lnlocked"), syscall.EEXIST},
		{`Rmr(f/x)`, rmr("/f/x"), syscall.ENOTDIR},
		{`Rmr(f/..)`, rmr("/f/.."), syscall.ENOTDIR},
	} {
		if got := c.op(other); got != c.want {
			t.Errorf("uid 2: %s: got %s, want %s", c.desc, got, c.want)
		}
	}

	// the root is searched as well before the last component is interpreted
	rootDir, err := fs.Open(root, "/", 0)
	if err != 0 {
		t.Fatal(err)
	}
	defer rootDir.Close(root)
	rootMode := rootDir.info.attr.Mode
	if err = rootDir.Chmod(root, 0700); err != 0 {
		t.Fatal(err)
	}
	for _, c := range []struct {
		desc string
		op   op
		want syscall.Errno
	}{
		{`Link(f, e/)`, link("/f", "/e/"), syscall.EACCES},
		{`Link(f, g/)`, link("/f", "/g/"), syscall.EACCES},
		{`Symlink(x, e/)`, symlink("/e/"), syscall.EACCES},
		{`Symlink(x, g/)`, symlink("/g/"), syscall.EACCES},
		{`Create(g/)`, create("/g/"), syscall.EACCES},
		{`Mkdir(/.)`, mkdir("/."), syscall.EACCES},
		{`Mkdir(/)`, mkdir("/"), syscall.EEXIST},
	} {
		if got := c.op(other); got != c.want {
			t.Errorf("uid 2, root 0700: %s: got %s, want %s", c.desc, got, c.want)
		}
	}
	if err = rootDir.Chmod(root, rootMode); err != 0 {
		t.Fatal(err)
	}
	if after := tree("/"); after != before {
		t.Fatalf("tree changed:\n%s\n%s", before, after)
	}

	// an ACL granted just now must be honored by the search permission check
	rule := &acl.Rule{Owner: 7, Mask: 7, NamedUsers: acl.Entries{{Id: 2, Perm: 7}}}
	if err := fs.SetFacl(owner, "/nox", acl.TypeAccess, rule); err != 0 {
		t.Fatal(err)
	}
	if err := fs.Mkdir(other, "/nox/new", 0777, 0); err != 0 {
		t.Fatalf("mkdir after granting ACL: %s", err)
	}
	noxDir, err := fs.Open(other, "/nox", 0)
	if err != 0 {
		t.Fatalf("open /nox after granting ACL: %s", err)
	}
	defer noxDir.Close(other)
	if err := noxDir.Chmod(other, 0777); err != syscall.EPERM {
		t.Fatalf("non-owner chmod on ACL dir: got %s, want %s", err, syscall.EPERM)
	}
}

// The source of Clone is looked up as an existing object, and the destination
// is created as a directory if the source is one.
func TestClone(t *testing.T) {
	fs := createTestFS(t)
	fs.rotateAccessLog = 1 << 30 // avoid rotating access log during TempDir cleanup
	ctx := meta.Background()
	if err := fs.MkdirAll(ctx, "/d/sub", 0777, 0); err != 0 {
		t.Fatal(err)
	}
	for _, p := range []string{"/f", "/d/keep", "/d/sub/keep"} {
		f, err := fs.Create(ctx, p, 0644, 0)
		if err != 0 {
			t.Fatal(err)
		}
		_ = f.Close(ctx)
	}
	if err := fs.Symlink(ctx, "d", "/lnd"); err != 0 {
		t.Fatal(err)
	}
	for _, c := range []struct {
		src, dst string
		typ      uint8
	}{
		{"/f", "/c1", meta.TypeFile},
		{"/lnd", "/c2", meta.TypeSymlink},
		{"/d/.", "/c3", meta.TypeDirectory},
		{"/d/sub/..", "/c4", meta.TypeDirectory},
		{"/lnd/", "/c5", meta.TypeDirectory},
		{"/d", "/c6/", meta.TypeDirectory},
	} {
		if err := fs.Clone(ctx, c.src, c.dst, false); err != 0 {
			t.Errorf("Clone(%s, %s): %s", c.src, c.dst, err)
			continue
		}
		fi, err := fs.Lstat(ctx, c.dst)
		if err != 0 || fi.attr.Typ != c.typ {
			t.Errorf("Clone(%s, %s): %+v, %s", c.src, c.dst, fi, err)
			continue
		}
		if c.typ == meta.TypeDirectory {
			if _, err := fs.Stat(ctx, c.dst+"/sub/keep"); err != 0 {
				t.Errorf("Clone(%s, %s) should copy the content of d: %s", c.src, c.dst, err)
			}
		}
	}
}

// Changes made by other clients are simulated by the metadata engine directly.
func TestRevalidateStaleCache(t *testing.T) {
	fs := createTestFS(t)
	fs.rotateAccessLog = 1 << 30 // avoid rotating access log during TempDir cleanup
	fs.conf.DirEntryTimeout, fs.conf.EntryTimeout, fs.conf.AttrTimeout = time.Hour, time.Hour, time.Hour
	root := meta.NewContext(1, 0, []uint32{0})
	other := meta.NewContext(1, 2, []uint32{3})
	changes := map[string]func(name string){
		"grant ACL": func(name string) {
			var inode Ino
			if err := fs.m.Lookup(root, meta.RootInode, name, &inode, &Attr{}, false); err != 0 {
				t.Fatal(err)
			}
			rule := &acl.Rule{Owner: 7, Mask: 7, NamedUsers: acl.Entries{{Id: 2, Perm: 7}}}
			if err := fs.m.SetFacl(root, inode, acl.TypeAccess, rule); err != 0 {
				t.Fatal(err)
			}
		},
		"recreate": func(name string) {
			var inode Ino
			if err := fs.m.Remove(root, meta.RootInode, name, true, meta.RmrDefaultThreads, nil); err != 0 {
				t.Fatal(err)
			}
			if err := fs.m.Mkdir(root, meta.RootInode, name, 0777, 0, 0, &inode, nil); err != 0 {
				t.Fatal(err)
			}
			if err := fs.m.Mkdir(root, inode, "sub", 0777, 0, 0, &inode, nil); err != 0 {
				t.Fatal(err)
			}
		},
	}
	ops := map[string]func(p string) syscall.Errno{
		"Mkdir": func(p string) syscall.Errno { return fs.Mkdir(other, p, 0777, 0) },
		"Create": func(p string) syscall.Errno {
			f, err := fs.Create(other, p, 0644, 0)
			if err == 0 {
				_ = f.Close(other)
			}
			return err
		},
	}
	var i int
	for cname, change := range changes {
		for oname, op := range ops {
			for _, sub := range []string{"new", "sub/new"} {
				i++
				dir := fmt.Sprintf("/d%d", i)
				if err := fs.Mkdir(root, dir, 0700, 0); err != 0 {
					t.Fatal(err)
				}
				if err := fs.Mkdir(root, dir+"/sub", 0777, 0); err != 0 {
					t.Fatal(err)
				}
				if err := op(dir + "/x"); err != syscall.EACCES {
					t.Fatalf("%s %s/x: %s", oname, dir, err)
				}
				change(dir[1:])
				if err := op(dir + "/" + sub); err != 0 {
					t.Errorf("%s %s/%s after %s: %s", oname, dir, sub, cname, err)
				}
			}
		}
	}
}

func TestChownStaleAttr(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(1, 0, []uint32{0})
	f, err := fs.Create(ctx, "/chown", 0644, 022)
	if err != 0 {
		t.Fatalf("create: %s", err)
	}
	_ = f.Close(ctx)
	check := func(name string, uid, gid uint32) {
		var attr meta.Attr
		if st := fs.m.GetAttr(ctx, f.inode, &attr); st != 0 || attr.Uid != uid || attr.Gid != gid {
			t.Fatalf("%s: uid=%d gid=%d, want %d %d (%s)", name, attr.Uid, attr.Gid, uid, gid, st)
		}
	}

	f, _ = fs.Open(ctx, "/chown", 0)
	defer f.Close(ctx)
	if e := f.Chown(ctx, 1000, 1000); e != 0 {
		t.Fatalf("chown: %s", e)
	}
	if e := f.Chown(ctx, 0, 0); e != 0 {
		t.Fatalf("chown back: %s", e)
	}
	check("same handle", 0, 0)

	_, _ = fs.Stat(ctx, "/chown")
	if st := fs.m.SetAttr(ctx, f.inode, meta.SetAttrUID|meta.SetAttrGID, 0, &meta.Attr{Uid: 2000, Gid: 2000}); st != 0 {
		t.Fatalf("setattr: %s", st)
	}
	g, _ := fs.Open(ctx, "/chown", 0)
	defer g.Close(ctx)
	if e := g.Chown(ctx, 0, 0); e != 0 {
		t.Fatalf("chown with stale attr: %s", e)
	}
	check("stale attr", 0, 0)

	if e := g.Chown(ctx, math.MaxUint32, 7); e != 0 {
		t.Fatalf("chown(-1, 7): %s", e)
	}
	check("chown(-1, 7)", 0, 7)
	if e := g.Chown(ctx, math.MaxUint32, math.MaxUint32); e != 0 {
		t.Fatalf("chown(-1, -1): %s", e)
	}
	check("chown(-1, -1)", 0, 7)
}

func createTestFS(t testing.TB) *FileSystem {
	objStore, _ := object.CreateStorage("mem", "", "", "", "")
	return createTestFSWithStorage(t, objStore, 4096)
}

// createTestFSWithStorage builds a FileSystem on the given object storage with
// no block cache, so every read goes to the storage. blockSize is in KiB.
func createTestFSWithStorage(t testing.TB, objStore object.ObjectStorage, blockSize int) *FileSystem {
	m := meta.NewClient("memkv://", nil)
	format := &meta.Format{
		Name:      "test",
		BlockSize: blockSize,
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
	store := chunk.NewCachedStore(objStore, *conf.Chunk, nil)
	jfs, err := NewFileSystem(&conf, m, store, nil)
	if err != nil {
		t.Fatalf("initialize  failed: %s", err)
	}
	jfs.checkAccessFile = time.Millisecond
	jfs.rotateAccessLog = 500
	t.Cleanup(func() { _ = jfs.Close() })
	return jfs
}

func TestCloseStopsGoroutines(t *testing.T) {
	countBackground := func() int {
		buf := make([]byte, 1<<20)
		for {
			n := runtime.Stack(buf, true)
			if n < len(buf) {
				buf = buf[:n]
				break
			}
			buf = make([]byte, len(buf)*2)
		}
		var cnt int
		for _, fn := range []string{"cleanupAttrCache(", "cleanupEntryCache(", "flushLog("} {
			cnt += strings.Count(string(buf), fn)
		}
		return cnt
	}
	before := countBackground()
	jfs := createTestFS(t)
	jfs.rotateAccessLog = 1 << 30
	ctx := meta.NewContext(1, 0, []uint32{0})
	if _, e := jfs.Stat(ctx, "/"); e != 0 {
		t.Fatalf("stat /: %s", e)
	}
	if err := jfs.Close(); err != nil {
		t.Fatalf("close: %s", err)
	}
	if c := countBackground(); c != before {
		t.Fatalf("%d background goroutines left after close", c-before)
	}
	data, err := os.ReadFile(jfs.conf.AccessLog)
	if err != nil {
		t.Fatalf("read access log: %s", err)
	}
	if !strings.Contains(string(data), "Stat (/)") {
		t.Fatalf("access log is not flushed after close: %q", data)
	}
	_ = jfs.Close() // closing twice should be safe
}

// gatedStorage counts how many Get calls are in flight at the same time. Each Get
// waits until `want` calls have arrived or `timeout` passes, so callers that are
// serialized upstream show up as maxInflight == 1 instead of a flaky timing gap.
type gatedStorage struct {
	object.ObjectStorage
	want        int32
	timeout     time.Duration
	arrived     int32
	inflight    int32
	maxInflight int32
	release     chan struct{}
	once        sync.Once
}

func newGatedStorage(base object.ObjectStorage, want int, timeout time.Duration) *gatedStorage {
	return &gatedStorage{ObjectStorage: base, want: int32(want), timeout: timeout, release: make(chan struct{})}
}

func (g *gatedStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	cur := atomic.AddInt32(&g.inflight, 1)
	defer atomic.AddInt32(&g.inflight, -1)
	for {
		old := atomic.LoadInt32(&g.maxInflight)
		if cur <= old || atomic.CompareAndSwapInt32(&g.maxInflight, old, cur) {
			break
		}
	}
	if atomic.AddInt32(&g.arrived, 1) >= g.want {
		g.once.Do(func() { close(g.release) })
	}
	select {
	case <-g.release:
	case <-time.After(g.timeout):
	}
	return g.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

// Positioned reads on one File must not wait for each other: HBase issues many
// preads on a single open HFile from different handler threads, and each read of
// an uncached block costs one round trip to the object storage.
func TestFileConcurrentPread(t *testing.T) {
	const (
		blockSize = 64 << 10
		readers   = 4
		readLen   = 4096
	)
	base, _ := object.CreateStorage("mem", "", "", "", "")
	gated := newGatedStorage(base, readers, 2*time.Second)
	fs := createTestFSWithStorage(t, gated, blockSize>>10)
	ctx := meta.NewContext(1, 1, []uint32{2})

	// 6 blocks; the reads below stay away from block 0 and from the last 32 KiB,
	// which are the two places the reader starts readahead on its own.
	data := make([]byte, 6*blockSize)
	for i := range data {
		data[i] = byte(i * 7)
	}
	f, err := fs.Create(ctx, "/pread", 0644, 022)
	if err != 0 {
		t.Fatalf("create: %s", err)
	}
	if _, err := f.Write(ctx, data); err != 0 {
		t.Fatalf("write: %s", err)
	}
	if err := f.Close(ctx); err != 0 {
		t.Fatalf("close: %s", err)
	}

	f, err = fs.Open(ctx, "/pread", vfs.MODE_MASK_R)
	if err != 0 {
		t.Fatalf("open: %s", err)
	}
	defer f.Close(ctx)

	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for i := 0; i < readers; i++ {
		off := int64((i + 1) * blockSize)
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, readLen)
			n, err := f.Pread(ctx, buf, off)
			if err != nil || n != readLen {
				errs <- fmt.Errorf("pread at %d: (%d,%v)", off, n, err)
				return
			}
			if !bytes.Equal(buf, data[off:off+readLen]) {
				errs <- fmt.Errorf("pread at %d: data mismatch", off)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := atomic.LoadInt32(&gated.arrived); got != readers {
		t.Fatalf("expected %d storage reads (one per uncached block), got %d", readers, got)
	}
	if got := atomic.LoadInt32(&gated.maxInflight); got != readers {
		t.Fatalf("expected %d concurrent storage reads from one file, got %d", readers, got)
	}
}

// Close must wait for positioned reads that are already in flight, the way the
// FUSE path drains readers with handle.Wlock: otherwise a slow read observes the
// closed reader and returns EOF instead of data.
func TestFileCloseWaitsForPread(t *testing.T) {
	const (
		blockSize = 64 << 10
		readLen   = 4096
	)
	for _, flags := range []uint32{vfs.MODE_MASK_R, 0} {
		t.Run(fmt.Sprintf("flags=%d", flags), func(t *testing.T) {
			base, _ := object.CreateStorage("mem", "", "", "", "")
			// want=2 never arrives, so the single read below sits in Get for 2s.
			gated := newGatedStorage(base, 2, 2*time.Second)
			fs := createTestFSWithStorage(t, gated, blockSize>>10)
			ctx := meta.NewContext(1, 1, []uint32{2})

			data := make([]byte, 4*blockSize)
			for i := range data {
				data[i] = byte(i * 13)
			}
			f, err := fs.Create(ctx, "/pread-close", 0644, 022)
			if err != 0 {
				t.Fatalf("create: %s", err)
			}
			if _, err := f.Write(ctx, data); err != 0 {
				t.Fatalf("write: %s", err)
			}
			if err := f.Close(ctx); err != 0 {
				t.Fatalf("close: %s", err)
			}

			f, err = fs.Open(ctx, "/pread-close", flags)
			if err != 0 {
				t.Fatalf("open: %s", err)
			}
			type result struct {
				n   int
				err error
			}
			got := make(chan result, 1)
			off := int64(blockSize)
			buf := make([]byte, readLen)
			go func() {
				n, err := f.Pread(ctx, buf, off)
				got <- result{n, err}
			}()
			deadline := time.Now().Add(5 * time.Second)
			for atomic.LoadInt32(&gated.arrived) == 0 {
				if time.Now().After(deadline) {
					t.Fatal("pread never reached the storage")
				}
				time.Sleep(time.Millisecond)
			}

			if err := f.Close(ctx); err != 0 {
				t.Fatalf("close: %s", err)
			}
			// A drained read has already returned; one still stuck in Get needs ~2s.
			var r result
			select {
			case r = <-got:
			case <-time.After(time.Second):
				t.Fatal("Close returned while a positioned read was still in flight")
			}
			if r.err != nil || r.n != readLen {
				t.Fatalf("pread during close: (%d,%v), want (%d,<nil>)", r.n, r.err, readLen)
			}
			if !bytes.Equal(buf, data[off:off+readLen]) {
				t.Fatal("pread during close returned wrong data")
			}
			// A file opened without flags may be read again after Close.
			if _, err := f.Pread(ctx, buf, off); flags != 0 && err != syscall.EBADF {
				t.Fatalf("pread after close: %v, want EBADF", err)
			}
		})
	}
}

// errWriter fails every Flush, as a writer whose uploads keep failing does.
type errWriter struct{ vfs.FileWriter }

func (errWriter) Flush(meta.Context) syscall.Errno { return syscall.EIO }

// eagainReader asks for a retry on its first Read, as the regular reader does
// when a slice arrives with fewer bytes than the request.
type eagainReader struct {
	vfs.FileReader
	calls int32
}

func (r *eagainReader) Read(ctx meta.Context, off uint64, buf []byte) (int, syscall.Errno) {
	if atomic.AddInt32(&r.calls, 1) == 1 {
		return 0, syscall.EAGAIN
	}
	return r.FileReader.Read(ctx, off, buf)
}

// Pread paths that never reach a reader or that leave it early: an internal
// file served from memory, a failing flush of pending writes, and a reader
// asking for a retry.
func TestFilePreadFallbacks(t *testing.T) {
	fs := createTestFS(t)
	ctx := meta.NewContext(0, 0, []uint32{0}) // .config is 0400

	cfg, err := fs.Open(ctx, "/.config", vfs.MODE_MASK_R)
	if err != 0 {
		t.Fatalf("open .config: %s", err)
	}
	defer cfg.Close(ctx)
	size := cfg.info.Size()
	if size == 0 {
		t.Fatal(".config is empty")
	}
	buf := make([]byte, size)
	off := size / 2
	n, perr := cfg.Pread(ctx, buf, off)
	if perr != nil || int64(n) != size-off {
		t.Fatalf("pread .config at %d: (%d,%v), want (%d,<nil>)", off, n, perr, size-off)
	}
	if !bytes.Equal(buf[:n], cfg.data[off:]) {
		t.Fatal("pread .config returned wrong data")
	}
	if cfg.rdata != nil {
		t.Fatal("pread of an in-memory file opened a reader")
	}

	f, err := fs.Create(ctx, "/pread-fallback", 0644, 022)
	if err != 0 {
		t.Fatalf("create: %s", err)
	}
	defer f.Close(ctx)
	data := bytes.Repeat([]byte("pread"), 1024)
	if _, err := f.Write(ctx, data); err != 0 {
		t.Fatalf("write: %s", err)
	}
	w := f.wdata
	f.wdata = errWriter{w}
	if _, perr := f.Pread(ctx, buf[:16], 0); perr != syscall.EIO {
		t.Fatalf("pread with failing flush: %v, want EIO", perr)
	}
	f.wdata = w

	if _, perr := f.Pread(ctx, buf[:16], 0); perr != nil {
		t.Fatalf("pread: %v", perr)
	}
	r := &eagainReader{FileReader: f.rdata}
	f.rdata = r
	n, perr = f.Pread(ctx, buf[:16], 8)
	if perr != nil || n != 16 || !bytes.Equal(buf[:16], data[8:24]) {
		t.Fatalf("pread after EAGAIN: (%d,%v)", n, perr)
	}
	if got := atomic.LoadInt32(&r.calls); got != 2 {
		t.Fatalf("reader called %d times, want 2 (EAGAIN, then data)", got)
	}
}
