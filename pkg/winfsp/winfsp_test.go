//go:build windows
// +build windows

/*
 * JuiceFS, Copyright 2024 Juicedata, Inc.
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

package winfsp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/fs"

	"github.com/google/uuid"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/winfsp/cgofuse/fuse"
)

// memkv persists its "setting" blob to this fixed path (see pkg/meta/tkv_mem.go).
// On Windows "/tmp" resolves to the current drive root and may not exist, and the
// file is shared across memkv clients, so we ensure the directory exists and
// remove any stale file to start each test from a clean, isolated state.
const memkvSettingPath = "/tmp/juicefs.memkv.setting.json"

// newTestVFS builds an in-memory VFS (memkv meta + mem object store) so the test
// has no external dependencies and can run on the Windows CI runner as-is.
func newTestVFS(t *testing.T) *vfs.VFS {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(memkvSettingPath), 0o755); err != nil {
		t.Fatalf("prepare memkv setting dir: %s", err)
	}
	_ = os.Remove(memkvSettingPath)
	metaConf := meta.DefaultConf()
	metaConf.MountPoint = "z:"
	m := meta.NewClient("memkv://", metaConf)
	format := &meta.Format{
		Name:        "test",
		UUID:        uuid.New().String(),
		Storage:     "mem",
		BlockSize:   4096,
		Compression: "lz4",
		DirStats:    true,
	}
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	conf := &vfs.Config{
		Meta:    metaConf,
		Format:  *format,
		Version: "test",
		Chunk: &chunk.Config{
			BlockSize:  format.BlockSize * 1024,
			Compress:   format.Compression,
			MaxUpload:  2,
			BufferSize: 30 << 20,
			CacheSize:  10 << 20,
			CacheDir:   "memory",
		},
		FuseOpts: &vfs.FuseOptions{},
	}
	blob, _ := object.CreateStorage("mem", "", "", "", "")
	registry := prometheus.NewRegistry()
	registerer := prometheus.WrapRegistererWithPrefix("juicefs_", registry)
	store := chunk.NewCachedStore(blob, *conf.Chunk, registry)
	return vfs.NewVFS(conf, m, store, registerer, registry)
}

// TestReaddirBatch verifies that (j *juice).Readdir returns every entry of a
// directory that contains more than one meta batch (DirBatchNum) of children.
//
// It guards against the WinFsp-specific regression where a single vfs.Readdir
// call returned at most DirBatchNum entries, so directories were truncated to
// the first batch (e.g. 4096 files). The fix loops over batches until the whole
// directory has been filled; this test fails if that loop is removed.
func TestReaddirBatch(t *testing.T) {
	v := newTestVFS(t)
	ctx := vfs.NewLogContext(meta.Background())

	// Shrink the batch size so the multi-batch loop is exercised cheaply.
	const batchNum = 100
	old := meta.DirBatchNum
	meta.DirBatchNum = map[string]int{"kv": batchNum, "redis": batchNum, "db": batchNum}
	defer func() { meta.DirBatchNum = old }()

	// Create a directory spanning several batches plus a partial last batch.
	const total = batchNum*3 + 7
	de, st := v.Mkdir(ctx, 1, "bigdir", 0755, 0)
	if st != 0 {
		t.Fatalf("mkdir bigdir: %s", st)
	}
	parent := de.Inode
	for i := 0; i < total; i++ {
		if _, e := v.Mkdir(ctx, parent, fmt.Sprintf("d%05d", i), 0755, 0); e != 0 {
			t.Fatalf("mkdir d%05d: %s", i, e)
		}
	}

	j := &juice{vfs: v, conf: v.Conf, asRoot: true}
	j.Init()

	fh, errno := v.Opendir(ctx, parent, 0)
	if errno != 0 {
		t.Fatalf("opendir: %s", errno)
	}
	defer v.Releasedir(ctx, parent, fh)
	j.handlers[fh] = handleInfo{ino: parent}

	seen := make(map[string]bool, total)
	fill := func(name string, stat *fuse.Stat_t, ofst int64) bool {
		if name != "." && name != ".." {
			seen[name] = true
		}
		return true
	}

	if e := j.Readdir("/bigdir", fill, 0, fh); e != 0 {
		t.Fatalf("readdir returned error: %d", e)
	}

	if len(seen) != total {
		t.Fatalf("expected %d entries, got %d (regression: directory truncated to a single batch of %d?)",
			total, len(seen), batchNum)
	}
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("d%05d", i)
		if !seen[name] {
			t.Fatalf("missing entry %s", name)
		}
	}
}

// TestAttrToStatResetsFlags verifies that attrToStat does not leak Windows
// attribute flags between entries when the same Stat_t is reused, as Readdir does.
func TestAttrToStatResetsFlags(t *testing.T) {
	j := &juice{}
	var st fuse.Stat_t
	hidden := &meta.Attr{Typ: meta.TypeFile, Flags: meta.FlagWindowsHidden | meta.FlagWindowsSystem | meta.FlagWindowsArchive | meta.FlagImmutable}
	j.attrToStat(2, hidden, &st)
	want := uint32(fuse.UF_HIDDEN | fuse.UF_SYSTEM | fuse.UF_ARCHIVE | fuse.UF_READONLY)
	if st.Flags != want {
		t.Fatalf("hidden entry flags = %#x, want %#x", st.Flags, want)
	}
	j.attrToStat(3, &meta.Attr{Typ: meta.TypeFile}, &st)
	if st.Flags != 0 {
		t.Fatalf("plain entry inherited flags %#x from previous entry", st.Flags)
	}
}
func newTestJuice(t *testing.T) *juice {
	return newTestJuiceCached(t, 0)
}

// newTestJuiceCached is newTestJuice with attribute and entry caches enabled,
// like a mount with --attr-cache/--entry-cache.
func newTestJuiceCached(t *testing.T, timeout time.Duration) *juice {
	t.Helper()
	v := newTestVFS(t)
	v.Conf.AttrTimeout = timeout
	v.Conf.EntryTimeout = timeout
	v.Conf.DirEntryTimeout = timeout
	j := &juice{vfs: v, conf: v.Conf, asRoot: true, attrCacheTimeout: timeout}
	var err error
	if j.fs, err = fs.NewFileSystem(v.Conf, v.Meta, v.Store, nil); err != nil {
		t.Fatalf("new filesystem: %s", err)
	}
	j.Init()
	return j
}

func (j *juice) mustStat(t *testing.T, p string) *fuse.Stat_t {
	t.Helper()
	var st fuse.Stat_t
	if e := j.Getattr(p, &st, invalidFileHandle); e != 0 {
		t.Fatalf("getattr %s: %d", p, e)
	}
	return &st
}

func (j *juice) mustCreate(t *testing.T, p string) {
	t.Helper()
	e, fh := j.Create(p, fuse.O_CREAT|fuse.O_RDWR, 0644)
	if e != 0 {
		t.Fatalf("create %s: %d", p, e)
	}
	j.Release(p, fh)
}

var crtime0 = fuse.Timespec{Sec: time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC).Unix()}

// TestCreationTime checks that the Windows creation time survives the
// operations that used to reset it: Utimens (SetBasicInfo with access/write
// times), deleting and re-creating a name, and the "write temp file, then
// rename over the original" save pattern.
func TestCreationTime(t *testing.T) {
	j := newTestJuice(t)

	j.mustCreate(t, "/a.txt")
	if e := j.Setcrtime("/a.txt", crtime0); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	if got := j.mustStat(t, "/a.txt").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("setcrtime not stored: got %d want %d", got, crtime0.Sec)
	}

	// Utimens must change mtime only
	mt := fuse.Timespec{Sec: crtime0.Sec + 86400}
	if e := j.Utimens("/a.txt", []fuse.Timespec{{Sec: time.Now().Unix()}, mt}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	st := j.mustStat(t, "/a.txt")
	if st.Birthtim.Sec != crtime0.Sec {
		t.Fatalf("utimens changed creation time: %d", st.Birthtim.Sec)
	}
	if st.Mtim.Sec != mt.Sec {
		t.Fatalf("utimens did not set mtime: got %d want %d", st.Mtim.Sec, mt.Sec)
	}

	// delete + re-create within the tunnel period keeps the creation time
	if e := j.Unlink("/a.txt"); e != 0 {
		t.Fatalf("unlink: %d", e)
	}
	j.mustCreate(t, "/a.txt")
	if got := j.mustStat(t, "/a.txt").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("re-created file lost creation time: %d", got)
	}

	// rename a new file over the original keeps the original's creation time
	j.mustCreate(t, "/a.tmp")
	if e := j.Rename("/a.tmp", "/a.txt"); e != 0 {
		t.Fatalf("rename over: %d", e)
	}
	if got := j.mustStat(t, "/a.txt").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("rename over original lost creation time: %d", got)
	}

	// rename original away, then rename temp file to its name
	j.mustCreate(t, "/a.tmp")
	if e := j.Rename("/a.txt", "/a.bak"); e != 0 {
		t.Fatalf("rename away: %d", e)
	}
	if e := j.Rename("/a.tmp", "/a.txt"); e != 0 {
		t.Fatalf("rename back: %d", e)
	}
	if got := j.mustStat(t, "/a.txt").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("tunneled rename lost creation time: %d", got)
	}

	// an unrelated new file gets the current time
	j.mustCreate(t, "/b.txt")
	if got := j.mustStat(t, "/b.txt").Birthtim.Sec; time.Since(time.Unix(got, 0)) > time.Minute {
		t.Fatalf("new file has unexpected creation time %d", got)
	}
}

func TestNameTunnelExpire(t *testing.T) {
	var tn nameTunnel
	tn.put(1, "File.TXT", 1, 2)
	if s, n, ok := tn.take(1, "file.txt"); !ok || s != 1 || n != 2 {
		t.Fatalf("take: %d %d %v", s, n, ok)
	}
	if _, _, ok := tn.take(1, "file.txt"); ok {
		t.Fatal("entry should be consumed")
	}
	tn.put(1, "x", 3, 4)
	e := tn.entries[tn.key(1, "x")]
	e.expire = time.Now().Add(-time.Second)
	tn.entries[tn.key(1, "x")] = e
	if _, _, ok := tn.take(1, "x"); ok {
		t.Fatal("expired entry should not be returned")
	}
}

// Renaming a symlink over a file must keep the replaced file's creation time on
// the link itself, not on the link target.
func TestCreationTimeSymlinkOverwrite(t *testing.T) {
	j := newTestJuice(t)
	ctx := j.newContext()
	tb := fuse.Timespec{Sec: crtime0.Sec + 86400}
	j.mustCreate(t, "/b.txt")
	j.mustCreate(t, "/a.txt")
	if e := j.Setcrtime("/b.txt", tb); e != 0 {
		t.Fatalf("setcrtime b: %d", e)
	}
	if e := j.Setcrtime("/a.txt", crtime0); e != 0 {
		t.Fatalf("setcrtime a: %d", e)
	}
	if _, e := j.vfs.Symlink(ctx, "b.txt", 1, "l"); e != 0 {
		t.Fatalf("symlink: %s", e)
	}
	if e := j.Rename("/l", "/a.txt"); e != 0 {
		t.Fatalf("rename link over a: %d", e)
	}
	if got := j.mustStat(t, "/b.txt").Birthtim.Sec; got != tb.Sec {
		t.Fatalf("symlink target creation time changed: got %d want %d", got, tb.Sec)
	}
	fi, e := j.fs.Lstat(ctx, "/a.txt")
	if e != 0 {
		t.Fatalf("lstat a: %s", e)
	}
	if fi.Attr().Atime != crtime0.Sec {
		t.Fatalf("link did not keep replaced file's creation time: got %d want %d", fi.Attr().Atime, crtime0.Sec)
	}
}

// A creation time remembered for a deleted name must not move to an unrelated
// file after its parent directory is renamed or removed and recreated.
func TestCreationTimeParentChanged(t *testing.T) {
	j := newTestJuice(t)
	for _, step := range []string{"rename", "rmdir"} {
		if e := j.Mkdir("/d", 0755); e != 0 {
			t.Fatalf("%s: mkdir /d: %d", step, e)
		}
		j.mustCreate(t, "/d/a")
		if e := j.Setcrtime("/d/a", crtime0); e != 0 {
			t.Fatalf("%s: setcrtime: %d", step, e)
		}
		if e := j.Unlink("/d/a"); e != 0 {
			t.Fatalf("%s: unlink: %d", step, e)
		}
		if step == "rename" {
			if e := j.Rename("/d", "/e"); e != 0 {
				t.Fatalf("rename /d: %d", e)
			}
		} else if e := j.Rmdir("/d"); e != 0 {
			t.Fatalf("rmdir /d: %d", e)
		}
		if e := j.Mkdir("/d", 0755); e != 0 {
			t.Fatalf("%s: mkdir new /d: %d", step, e)
		}
		j.mustCreate(t, "/d/a")
		if got := j.mustStat(t, "/d/a").Birthtim.Sec; got == crtime0.Sec {
			t.Fatalf("%s: unrelated /d/a inherited creation time %d", step, got)
		}
		if step == "rename" {
			// like NTFS, the name stays tunneled in the renamed directory
			j.mustCreate(t, "/e/a")
			if got := j.mustStat(t, "/e/a").Birthtim.Sec; got != crtime0.Sec {
				t.Fatalf("rename: /e/a lost creation time: got %d", got)
			}
			j.Unlink("/e/a")
			j.Rmdir("/e")
		}
		j.Unlink("/d/a")
		j.Rmdir("/d")
	}
}

// Data written before Utimens must not reset the mtime that Utimens set when it
// is committed later (CopyFile sets LastWriteTime before closing the target).
func TestMtimeKeptAfterBufferedWrite(t *testing.T) {
	j := newTestJuice(t)
	e, fh := j.Create("/w.txt", fuse.O_CREAT|fuse.O_RDWR, 0644)
	if e != 0 {
		t.Fatalf("create: %d", e)
	}
	buf := make([]byte, 1<<20)
	if n := j.Write("/w.txt", buf, 0, fh); n != len(buf) {
		t.Fatalf("write: %d", n)
	}
	mt := fuse.Timespec{Sec: crtime0.Sec + 3600}
	if e := j.Utimens("/w.txt", []fuse.Timespec{{Sec: time.Now().Unix()}, mt}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	j.Flush("/w.txt", fh)
	j.Release("/w.txt", fh)
	time.Sleep(2 * time.Second) // let any background commit finish
	if got := j.mustStat(t, "/w.txt").Mtim.Sec; got != mt.Sec {
		t.Fatalf("mtime reset by buffered write: got %d want %d", got, mt.Sec)
	}
}

// When only LastAccessTime is set, WinFsp fills the unchanged LastWriteTime with
// the current value; that must not roll mtime back over data still buffered.
func TestMtimeNotRolledBackByAccessOnlyUpdate(t *testing.T) {
	j := newTestJuice(t)
	e, fh := j.Create("/r.txt", fuse.O_CREAT|fuse.O_RDWR, 0644)
	if e != 0 {
		t.Fatalf("create: %d", e)
	}
	old := fuse.Timespec{Sec: crtime0.Sec + 7200}
	if e := j.Utimens("/r.txt", []fuse.Timespec{old, old}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	buf := make([]byte, 1<<20)
	if n := j.Write("/r.txt", buf, 0, fh); n != len(buf) {
		t.Fatalf("write: %d", n)
	}
	var st fuse.Stat_t
	if e := j.Getattr("/r.txt", &st, fh); e != 0 {
		t.Fatalf("getattr: %d", e)
	}
	cur := fuse.Timespec{Sec: st.Mtim.Sec, Nsec: st.Mtim.Nsec / 100 * 100} // FILETIME precision
	if e := j.Utimens("/r.txt", []fuse.Timespec{{Sec: time.Now().Unix()}, cur}); e != 0 {
		t.Fatalf("utimens access only: %d", e)
	}
	j.Flush("/r.txt", fh)
	j.Release("/r.txt", fh)
	if got := j.mustStat(t, "/r.txt").Mtim.Sec; got == old.Sec {
		t.Fatalf("mtime rolled back to %d over buffered write", got)
	}
}

// metaMtime reads mtime from the metadata engine, bypassing all client caches.
func (j *juice) metaMtime(t *testing.T, p string) int64 {
	t.Helper()
	fi, e := j.fs.Lstat(j.newContext(), p)
	if e != 0 {
		t.Fatalf("lstat %s: %s", p, e)
	}
	var attr meta.Attr
	if e := j.vfs.Meta.GetAttr(j.newContext(), fi.Inode(), &attr); e != 0 {
		t.Fatalf("getattr %s: %s", p, e)
	}
	return attr.Mtime
}

// Restoring a directory's mtime after changing its children (robocopy /DCOPY:T,
// Explorer folder copy) must work while the old mtime is still cached.
func TestDirMtimeRestoredWithAttrCache(t *testing.T) {
	j := newTestJuiceCached(t, 5*time.Second)
	if e := j.Mkdir("/d", 0755); e != 0 {
		t.Fatalf("mkdir: %d", e)
	}
	old := fuse.Timespec{Sec: crtime0.Sec + 3600}
	if e := j.Utimens("/d", []fuse.Timespec{old, old}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	j.mustStat(t, "/d") // caches the old mtime
	j.mustCreate(t, "/d/x")
	if got := j.metaMtime(t, "/d"); got == old.Sec {
		t.Fatalf("creating a child did not change directory mtime")
	}
	if e := j.Utimens("/d", []fuse.Timespec{{Sec: time.Now().Unix()}, old}); e != 0 {
		t.Fatalf("utimens restore: %d", e)
	}
	if got := j.metaMtime(t, "/d"); got != old.Sec {
		t.Fatalf("directory mtime not restored: got %d want %d", got, old.Sec)
	}
}

// Overwriting an empty file and setting the mtime it already had (CopyFile onto
// a 0-byte target with the same LastWriteTime) must keep that mtime.
func TestMtimeKeptOverwritingEmptyFile(t *testing.T) {
	j := newTestJuiceCached(t, 5*time.Second)
	j.mustCreate(t, "/z")
	mt := fuse.Timespec{Sec: crtime0.Sec + 1800}
	if e := j.Utimens("/z", []fuse.Timespec{mt, mt}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	e, fh := j.Open("/z", fuse.O_RDWR)
	if e != 0 {
		t.Fatalf("open: %d", e)
	}
	buf := make([]byte, 1<<20)
	if n := j.Write("/z", buf, 0, fh); n != len(buf) {
		t.Fatalf("write: %d", n)
	}
	if e := j.Utimens("/z", []fuse.Timespec{{Sec: time.Now().Unix()}, mt}); e != 0 {
		t.Fatalf("utimens after write: %d", e)
	}
	j.Flush("/z", fh)
	j.Release("/z", fh)
	if got := j.metaMtime(t, "/z"); got != mt.Sec {
		t.Fatalf("mtime reset by buffered write: got %d want %d", got, mt.Sec)
	}
}

// When the tunnel is full of live names the oldest one is forgotten, a new name
// is never dropped.
func TestNameTunnelEvictsOldest(t *testing.T) {
	var tn nameTunnel
	for i := 0; i < tunnelMaxEntries; i++ {
		tn.put(1, fmt.Sprintf("f%d", i), int64(i), 0)
		if i == 0 {
			time.Sleep(time.Millisecond) // make /f0 clearly the oldest
		}
	}
	tn.put(1, "new", 42, 0)
	if s, _, ok := tn.take(1, "new"); !ok || s != 42 {
		t.Fatalf("new name dropped when tunnel is full")
	}
	if _, _, ok := tn.take(1, "f0"); ok {
		t.Fatalf("oldest name was not evicted")
	}
	if len(tn.entries) != tunnelMaxEntries-1 {
		t.Fatalf("unexpected tunnel size %d", len(tn.entries))
	}
}

// Tunnel keys follow the mount's case sensitivity.
func TestNameTunnelCaseSensitivity(t *testing.T) {
	tn := nameTunnel{caseSensitive: true}
	tn.put(1, "A.txt", 1, 0)
	if _, _, ok := tn.take(1, "a.txt"); ok {
		t.Fatalf("case-sensitive tunnel matched a different case")
	}
	if _, _, ok := tn.take(1, "A.txt"); !ok {
		t.Fatalf("case-sensitive tunnel lost the exact name")
	}
}

// Changing only the case of a directory name keeps the names tunneled inside it
// on a case-insensitive mount.
func TestCreationTimeDirCaseOnlyRename(t *testing.T) {
	v := newTestVFS(t)
	v.Conf.Meta.CaseInsensi = true
	j := &juice{vfs: v, conf: v.Conf, asRoot: true}
	var err error
	if j.fs, err = fs.NewFileSystem(v.Conf, v.Meta, v.Store, nil); err != nil {
		t.Fatalf("new filesystem: %s", err)
	}
	j.Init()
	if e := j.Mkdir("/Dir", 0755); e != 0 {
		t.Fatalf("mkdir: %d", e)
	}
	j.mustCreate(t, "/Dir/a")
	if e := j.Setcrtime("/Dir/a", crtime0); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	if e := j.Unlink("/Dir/a"); e != 0 {
		t.Fatalf("unlink: %d", e)
	}
	if e := j.Rename("/Dir", "/dir"); e != 0 {
		t.Fatalf("case-only rename: %d", e)
	}
	j.mustCreate(t, "/dir/a")
	if got := j.mustStat(t, "/dir/a").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("case-only directory rename dropped tunneled name: got %d", got)
	}
}

// A negative nanosecond part (how WinFsp converts some FILETIMEs) must not
// overflow the stored creation time.
func TestCreationTimeNegativeNsec(t *testing.T) {
	j := newTestJuice(t)
	j.mustCreate(t, "/n.txt")
	if e := j.Setcrtime("/n.txt", fuse.Timespec{Sec: crtime0.Sec, Nsec: -100}); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	st := j.mustStat(t, "/n.txt")
	if st.Birthtim.Sec != crtime0.Sec-1 || st.Birthtim.Nsec != 1e9-100 {
		t.Fatalf("got %d.%09d, want %d.%09d", st.Birthtim.Sec, st.Birthtim.Nsec, crtime0.Sec-1, int64(1e9-100))
	}
}

// With caches enabled, data committed in the background while the handle stays
// open must not leave a stale mtime in the handle cache: WinFsp would pass it
// to Utimens when only LastAccessTime is set and roll mtime back.
func TestMtimeNotRolledBackAfterBackgroundCommit(t *testing.T) {
	j := newTestJuiceCached(t, 5*time.Second)
	j.mustCreate(t, "/b.txt")
	old := fuse.Timespec{Sec: crtime0.Sec + 900}
	if e := j.Utimens("/b.txt", []fuse.Timespec{old, old}); e != 0 {
		t.Fatalf("utimens: %d", e)
	}
	e, fh := j.Open("/b.txt", fuse.O_RDWR)
	if e != 0 {
		t.Fatalf("open: %d", e)
	}
	var st fuse.Stat_t
	if e := j.Getattr("/b.txt", &st, fh); e != 0 { // caches the old mtime for fh
		t.Fatalf("getattr: %d", e)
	}
	buf := make([]byte, 1<<20)
	if n := j.Write("/b.txt", buf, 0, fh); n != len(buf) {
		t.Fatalf("write: %d", n)
	}
	if e := j.vfs.FlushInode(j.newContext(), j.h2i(&fh)); e != 0 { // like a background commit
		t.Fatalf("flush: %s", e)
	}
	if e := j.Getattr("/b.txt", &st, fh); e != 0 {
		t.Fatalf("getattr: %d", e)
	}
	cur := fuse.Timespec{Sec: st.Mtim.Sec, Nsec: st.Mtim.Nsec / 100 * 100}
	if e := j.Utimens("/b.txt", []fuse.Timespec{{Sec: time.Now().Unix()}, cur}); e != 0 {
		t.Fatalf("utimens access only: %d", e)
	}
	j.Release("/b.txt", fh)
	if got := j.metaMtime(t, "/b.txt"); got == old.Sec {
		t.Fatalf("mtime rolled back to %d after background commit", got)
	}
}

// Like NTFS, directories never take part in creation time tunneling: a
// directory created where a file was deleted, or a file created where a
// directory was renamed away, gets a new creation time.
func TestCreationTimeNotTunneledAcrossTypes(t *testing.T) {
	j := newTestJuice(t)
	j.mustCreate(t, "/x")
	if e := j.Setcrtime("/x", crtime0); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	if e := j.Unlink("/x"); e != 0 {
		t.Fatalf("unlink: %d", e)
	}
	if e := j.Mkdir("/x", 0755); e != 0 {
		t.Fatalf("mkdir: %d", e)
	}
	if got := j.mustStat(t, "/x").Birthtim.Sec; got == crtime0.Sec {
		t.Fatalf("directory inherited the creation time of a deleted file")
	}
	if e := j.Mkdir("/y", 0755); e != 0 {
		t.Fatalf("mkdir: %d", e)
	}
	if e := j.Setcrtime("/y", crtime0); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	if e := j.Rename("/y", "/y2"); e != 0 {
		t.Fatalf("rename: %d", e)
	}
	j.mustCreate(t, "/y")
	if got := j.mustStat(t, "/y").Birthtim.Sec; got == crtime0.Sec {
		t.Fatalf("file inherited the creation time of a renamed directory")
	}
}

// Tunneling must work for files directly in the mount root when the volume is
// mounted with --subdir: the logical root inode differs from the parent inode
// stored in the file attributes.
func TestCreationTimeWithSubdir(t *testing.T) {
	v := newTestVFS(t)
	if e := v.Meta.Chroot(meta.Background(), "probe", false); e != 0 {
		t.Fatalf("chroot: %s", e)
	}
	j := &juice{vfs: v, conf: v.Conf, asRoot: true}
	var err error
	if j.fs, err = fs.NewFileSystem(v.Conf, v.Meta, v.Store, nil); err != nil {
		t.Fatalf("new filesystem: %s", err)
	}
	j.Init()
	if e := j.Mkdir("/next", 0755); e != 0 {
		t.Fatalf("mkdir: %d", e)
	}
	for _, p := range []string{"/subfile", "/next/subfile"} {
		j.mustCreate(t, p)
		if e := j.Setcrtime(p, crtime0); e != 0 {
			t.Fatalf("setcrtime %s: %d", p, e)
		}
		if e := j.Unlink(p); e != 0 {
			t.Fatalf("unlink %s: %d", p, e)
		}
		j.mustCreate(t, p)
		if got := j.mustStat(t, p).Birthtim.Sec; got != crtime0.Sec {
			t.Fatalf("%s lost creation time under --subdir: got %d", p, got)
		}
	}
	// same through the rename save pattern in the mount root
	j.mustCreate(t, "/r.txt")
	if e := j.Setcrtime("/r.txt", crtime0); e != 0 {
		t.Fatalf("setcrtime: %d", e)
	}
	j.mustCreate(t, "/r.tmp")
	if e := j.Rename("/r.txt", "/r.bak"); e != 0 {
		t.Fatalf("rename away: %d", e)
	}
	if e := j.Rename("/r.tmp", "/r.txt"); e != 0 {
		t.Fatalf("rename back: %d", e)
	}
	if got := j.mustStat(t, "/r.txt").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("rename save in subdir root lost creation time: got %d", got)
	}
}

// A rename must use the inode the metadata engine actually moved, not a stale
// cached one: another client may have replaced the source name meanwhile.
func TestCreationTimeRenameWithStaleCache(t *testing.T) {
	a := newTestJuiceCached(t, 5*time.Second)
	b := &juice{vfs: a.vfs, conf: a.conf, asRoot: true} // a second client of the volume
	var err error
	if b.fs, err = fs.NewFileSystem(a.conf, a.vfs.Meta, a.vfs.Store, nil); err != nil {
		t.Fatalf("new filesystem: %s", err)
	}
	b.Init()
	t1, t2, t3 := crtime0, fuse.Timespec{Sec: crtime0.Sec + 86400}, fuse.Timespec{Sec: crtime0.Sec + 2*86400}
	a.mustCreate(t, "/source")
	a.mustCreate(t, "/dest")
	a.Setcrtime("/source", t2)
	a.Setcrtime("/dest", t1)
	a.mustStat(t, "/source") // client a caches both
	a.mustStat(t, "/dest")
	if e := b.Rename("/source", "/keeper"); e != 0 {
		t.Fatalf("b rename: %d", e)
	}
	b.mustCreate(t, "/source")
	b.Setcrtime("/source", t3)
	if e := a.Rename("/source", "/dest"); e != 0 {
		t.Fatalf("a rename: %d", e)
	}
	if got := b.mustStat(t, "/keeper").Birthtim.Sec; got != t2.Sec {
		t.Fatalf("keeper creation time changed: got %d want %d", got, t2.Sec)
	}
	if got := b.mustStat(t, "/dest").Birthtim.Sec; got != t1.Sec {
		t.Fatalf("dest creation time: got %d want %d", got, t1.Sec)
	}
}

// secondClient returns another client of the same volume with its own caches.
func secondClient(t *testing.T, a *juice) *juice {
	t.Helper()
	b := &juice{vfs: a.vfs, conf: a.conf, asRoot: true, attrCacheTimeout: a.attrCacheTimeout}
	var err error
	if b.fs, err = fs.NewFileSystem(a.conf, a.vfs.Meta, a.vfs.Store, nil); err != nil {
		t.Fatalf("new filesystem: %s", err)
	}
	b.Init()
	return b
}

// Unlink must tunnel the creation time of the file it actually deleted, not of
// a stale cached one replaced by another client.
func TestCreationTimeUnlinkWithStaleCache(t *testing.T) {
	a := newTestJuiceCached(t, 5*time.Second)
	b := secondClient(t, a)
	t1, t2 := crtime0, fuse.Timespec{Sec: crtime0.Sec + 86400}
	a.mustCreate(t, "/f")
	a.Setcrtime("/f", t1)
	a.mustStat(t, "/f") // a caches the old file
	if e := b.Rename("/f", "/g"); e != 0 {
		t.Fatalf("b rename: %d", e)
	}
	b.mustCreate(t, "/f")
	b.Setcrtime("/f", t2)
	if e := a.Unlink("/f"); e != 0 {
		t.Fatalf("a unlink: %d", e)
	}
	a.mustCreate(t, "/f")
	if got := secondClient(t, a).mustStat(t, "/f").Birthtim.Sec; got != t2.Sec {
		t.Fatalf("recreated file got %d, want the deleted file's %d", got, t2.Sec)
	}
}

// Renaming over a target replaced by another client keeps the creation time of
// the file actually replaced.
func TestCreationTimeRenameOverReplacedTarget(t *testing.T) {
	a := newTestJuiceCached(t, 5*time.Second)
	b := secondClient(t, a)
	t1, t2, t3 := crtime0, fuse.Timespec{Sec: crtime0.Sec + 86400}, fuse.Timespec{Sec: crtime0.Sec + 2*86400}
	a.mustCreate(t, "/source")
	a.mustCreate(t, "/dest")
	a.Setcrtime("/source", t1)
	a.Setcrtime("/dest", t2)
	a.mustStat(t, "/dest")
	if e := b.Rename("/dest", "/old"); e != 0 {
		t.Fatalf("b rename: %d", e)
	}
	b.mustCreate(t, "/dest")
	b.Setcrtime("/dest", t3)
	if e := a.Rename("/source", "/dest"); e != 0 {
		t.Fatalf("a rename: %d", e)
	}
	c := secondClient(t, a) // fresh caches
	if got := c.mustStat(t, "/dest").Birthtim.Sec; got != t3.Sec {
		t.Fatalf("dest got %d, want the replaced file's %d", got, t3.Sec)
	}
	if got := c.mustStat(t, "/old").Birthtim.Sec; got != t2.Sec {
		t.Fatalf("old dest changed: got %d want %d", got, t2.Sec)
	}
}

// linkOnce makes the attributes of p lose their parent like after a hard link
// on another client (Parent stays 0 after the extra link is removed).
func (j *juice) linkOnce(t *testing.T, p string) {
	t.Helper()
	fi, e := j.fs.Lstat(j.newContext(), p)
	if e != 0 {
		t.Fatalf("lstat: %s", e)
	}
	if _, e := j.vfs.Link(j.newContext(), fi.Inode(), 1, "zzlink"); e != 0 {
		t.Fatalf("link: %s", e)
	}
	if e := j.Unlink("/zzlink"); e != 0 {
		t.Fatalf("unlink link: %d", e)
	}
}

// Files that were hard linked once have no parent in their attributes; the
// tunnel must still work for them.
func TestCreationTimeHardLinkedFiles(t *testing.T) {
	j := newTestJuice(t)
	// delete and recreate
	j.mustCreate(t, "/h")
	j.linkOnce(t, "/h")
	j.Setcrtime("/h", crtime0)
	j.Unlink("/h")
	j.mustCreate(t, "/h")
	if got := j.mustStat(t, "/h").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("delete+create of a once-linked file lost creation time: %d", got)
	}
	// rename away and recreate
	j.mustCreate(t, "/k")
	j.linkOnce(t, "/k")
	j.Setcrtime("/k", crtime0)
	j.Rename("/k", "/k2")
	j.mustCreate(t, "/k")
	if got := j.mustStat(t, "/k").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("rename-away of a once-linked file lost creation time: %d", got)
	}
	// rename a once-linked file into a name just deleted
	j.mustCreate(t, "/n")
	j.Setcrtime("/n", crtime0)
	j.Unlink("/n")
	j.mustCreate(t, "/tmp")
	j.linkOnce(t, "/tmp")
	j.Rename("/tmp", "/n")
	if got := j.mustStat(t, "/n").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("once-linked file renamed into a deleted name: %d", got)
	}
	// renaming one hard link over another of the same file is a no-op
	j.mustCreate(t, "/s")
	fi, _ := j.fs.Lstat(j.newContext(), "/s")
	if _, e := j.vfs.Link(j.newContext(), fi.Inode(), 1, "s2"); e != 0 {
		t.Fatalf("link: %s", e)
	}
	j.Setcrtime("/s", crtime0)
	if e := j.Rename("/s", "/s2"); e != 0 {
		t.Fatalf("rename between links: %d", e)
	}
	if got := j.mustStat(t, "/s2").Birthtim.Sec; got != crtime0.Sec {
		t.Fatalf("rename between links changed creation time: %d", got)
	}
}
