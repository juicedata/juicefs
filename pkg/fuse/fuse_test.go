//go:build linux
// +build linux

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

//nolint:errcheck
package fuse

import (
	"bytes"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	gofuse "github.com/hanwen/go-fuse/v2/fuse"
	"github.com/hanwen/go-fuse/v2/posixtest"
	"github.com/juicedata/juicefs/pkg/chunk"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/pkg/xattr"
)

func format(url string) {
	m := meta.NewClient(url, nil)
	format := &meta.Format{
		Name:      "test",
		UUID:      uuid.New().String(),
		Storage:   "file",
		Bucket:    os.TempDir() + "/",
		BlockSize: 4096,
		DirStats:  true,
	}
	err := m.Init(format, true)
	if err != nil {
		log.Fatalf("format: %s", err)
	}
}

func mount(url, mp string) {
	if err := os.MkdirAll(mp, 0777); err != nil {
		log.Fatalf("create %s: %s", mp, err)
	}

	metaConf := meta.DefaultConf()
	metaConf.MountPoint = mp
	m := meta.NewClient(url, metaConf)
	format, err := m.Load(true)
	if err != nil {
		log.Fatalf("load setting: %s", err)
	}

	chunkConf := chunk.Config{
		BlockSize:   format.BlockSize * 1024,
		Compress:    format.Compression,
		MaxUpload:   20,
		MaxDownload: 200,
		BufferSize:  300 << 20,
		CacheSize:   1024,
		CacheDir:    "memory",
	}

	blob, err := object.CreateStorage(strings.ToLower(format.Storage), format.Bucket, format.AccessKey, format.SecretKey, format.SessionToken)
	if err != nil {
		log.Fatalf("object storage: %s", err)
	}
	blob = object.WithPrefix(blob, format.Name+"/")
	store := chunk.NewCachedStore(blob, chunkConf, nil)

	m.OnMsg(meta.CompactChunk, meta.MsgCallback(func(args ...interface{}) error {
		slices := args[0].([]meta.Slice)
		sliceId := args[1].(uint64)
		return vfs.Compact(chunkConf, store, slices, sliceId, 0)
	}))

	conf := &vfs.Config{
		Meta:     metaConf,
		Format:   *format,
		Chunk:    &chunkConf,
		FuseOpts: &vfs.FuseOptions{},
	}

	err = m.NewSession(true)
	if err != nil {
		log.Fatalf("new session: %s", err)
	}

	conf.AttrTimeout = time.Second
	conf.EntryTimeout = time.Second
	conf.DirEntryTimeout = time.Second
	conf.HideInternal = true
	v := vfs.NewVFS(conf, m, store, nil, nil)
	err = Serve(v, "", true, true)
	if err != nil {
		log.Fatalf("fuse server err: %s\n", err)
	}
	_ = m.CloseSession()
}

func umount(mp string, force bool) {
	var cmd *exec.Cmd
	if _, err := exec.LookPath("fusermount"); err == nil {
		if force {
			cmd = exec.Command("fusermount", "-uz", mp)
		} else {
			cmd = exec.Command("fusermount", "-u", mp)
		}
	} else {
		if force {
			cmd = exec.Command("umount", "-l", mp)
		} else {
			cmd = exec.Command("umount", mp)
		}
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		log.Print(string(out))
	}
}

func waitMountpoint(mp string) chan error {
	ch := make(chan error, 1)
	for i := 0; i < 20; i++ {
		time.Sleep(time.Millisecond * 500)
		st, err := os.Stat(mp)
		if err == nil {
			if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys.Ino == 1 {
				// Run go-fuse's WaitMount (pollHack) so Linux disables _OP_POLL
				// before subtests open FUSE files in the same process (hanwen/go-fuse#165).
				ch <- WaitMount()
				return ch
			}
		}
	}
	ch <- errors.New("not ready in 10 seconds")
	return ch
}

func setUp(metaUrl, mp string) error {
	format(metaUrl)
	go mount(metaUrl, mp)
	return <-waitMountpoint(mp)
}

func cleanup(mp string) {
	parent, err := os.Open(mp)
	if err != nil {
		return
	}
	defer parent.Close()
	names, err := parent.Readdirnames(-1)
	if err != nil {
		return
	}
	for _, n := range names {
		os.RemoveAll(filepath.Join(mp, n))
	}
}

func StatFS(t *testing.T, mp string) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(mp, &st); err != nil {
		t.Fatal(err)
	}
	if st.Bsize != 4096 {
		t.Fatalf("bsize should be 4096 but got %d ", st.Bsize)
	}
	if st.Blocks-st.Bavail != 0 {
		t.Fatalf("used blocks should be 0 but got %d", st.Blocks-st.Bavail)
	}
	if st.Files-st.Ffree != 0 {
		t.Fatalf("used files should be 0 but got %d", st.Files)
	}
}

func Xattrs(t *testing.T, mp string) {
	path := filepath.Join(mp, "myfile")
	os.WriteFile(path, []byte(""), 0644)

	const prefix = "user."
	var value = []byte("test-attr-value")
	if err := xattr.Set(path, prefix+"test", value); err != nil {
		t.Fatal(err)
	}
	if _, err := xattr.List(path); err != nil {
		t.Fatal(err)
	}

	if data, err := xattr.Get(path, prefix+"test"); err != nil {
		t.Fatal(err)
	} else if !bytes.Equal(data, value) {
		t.Fatalf("expect %v bot got %v", value, data)
	}
	if err := xattr.Remove(path, prefix+"test"); err != nil {
		t.Fatal(err)
	}
	// One can also specify the flags parameter to be passed to the OS.
	if err := xattr.SetWithFlags(path, prefix+"test", []byte("test-attr-value2"), xattr.XATTR_CREATE); err != nil {
		t.Fatal(err)
	}
}

func Flock(t *testing.T, mp string) {
	path := filepath.Join(mp, "go-lock.lock")
	os.WriteFile(path, []byte(""), 0644)

	fileLock := flock.New(path)
	locked, err := fileLock.TryLock()
	if err != nil {
		t.Fatalf("try lock: %s", err)
	}
	if locked {
		fileLock.Unlock()
	} else {
		t.Fatal("no lock")
	}
}

func PosixLock(t *testing.T, mp string) {
	path := filepath.Join(mp, "go-lock.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString("hello")
	if err := f.Sync(); err != nil {
		t.Fatalf("fsync: %s", err)
	}
	var fl syscall.Flock_t
	fl.Pid = int32(os.Getpid())
	fl.Type = syscall.F_WRLCK
	fl.Whence = io.SeekStart
	err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &fl)
	for err == syscall.EAGAIN {
		err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &fl)
	}
	if err != nil {
		t.Fatalf("lock: %s", err)
	}
	if err = syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &fl); err != nil {
		t.Fatalf("getlk: %s", err)
	}
	if int(fl.Pid) != os.Getpid() {
		t.Fatalf("pid: %d != %d", fl.Pid, os.Getpid())
	}
	fl.Type = syscall.F_UNLCK
	if err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &fl); err != nil {
		t.Fatalf("unlock: %s", err)
	}
}

func TestFUSE(t *testing.T) {
	f, err := os.CreateTemp("", "meta")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	metaUrl := "sqlite3://" + f.Name()
	mp, err := os.MkdirTemp("", "mp")
	if err != nil {
		t.Fatal(err)
	}
	err = setUp(metaUrl, mp)
	if err != nil {
		t.Fatalf("setup: %s", err)
	}
	defer umount(mp, true)

	t.Run("StatFS", func(t *testing.T) {
		StatFS(t, mp)
	})
	delete(posixtest.All, "FdLeak")
	delete(posixtest.All, "FcntlFlockLocksFile") // FIXME: check gofuse in posixtest/posixtest_test.go
	posixtest.All["Xattrs"] = Xattrs
	posixtest.All["Flock"] = Flock
	posixtest.All["POSIXLock"] = PosixLock
	for c, f := range posixtest.All {
		cleanup(mp)
		t.Run(c, func(t *testing.T) {
			f(t, mp)
		})
	}
}

func TestSetAttrWritebackFlushFlags(t *testing.T) {
	metaConf := meta.DefaultConf()
	m := meta.NewClient("memkv://", metaConf)
	format := &meta.Format{
		Name:      "test",
		UUID:      uuid.New().String(),
		Storage:   "mem",
		BlockSize: 4096,
		DirStats:  true,
	}
	if err := m.Init(format, true); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	blob, err := object.CreateStorage("mem", "", "", "", "")
	if err != nil {
		t.Fatalf("create mem storage: %s", err)
	}
	chunkConf := chunk.Config{
		BlockSize:   format.BlockSize * 1024,
		MaxUpload:   2,
		MaxDownload: 200,
		BufferSize:  30 << 20,
		CacheDir:    "memory",
		CacheSize:   10 << 20,
	}
	store := chunk.NewCachedStore(blob, chunkConf, nil)
	conf := &vfs.Config{
		Meta:                 metaConf,
		Format:               *format,
		Chunk:                &chunkConf,
		FuseOpts:             &vfs.FuseOptions{EnableWriteback: true},
		NonDefaultPermission: true,
	}
	v := vfs.NewVFS(conf, m, store, nil, nil)
	fs := newFileSystem(conf, v)

	rootCtx := vfs.NewLogContext(meta.Background())
	entry, fh, st := v.Create(rootCtx, meta.RootInode, "append.log", 0644, 0, syscall.O_WRONLY|syscall.O_APPEND)
	if st != 0 {
		t.Fatalf("create append.log: %s", st)
	}
	defer v.Release(rootCtx, entry.Inode, fh)

	if st := m.SetAttr(meta.Background(), entry.Inode, meta.SetAttrAtime|meta.SetAttrMtime, 0, &meta.Attr{Atime: 1000, Mtime: 2000}); st != 0 {
		t.Fatalf("init times: %s", st)
	}
	if st := m.SetAttr(meta.Background(), entry.Inode, meta.SetAttrFlag, 0, &meta.Attr{Flags: meta.FlagAppend}); st != 0 {
		t.Fatalf("set FlagAppend: %s", st)
	}

	callSetAttr := func(valid uint32, mode, uid, gid uint32, atime, mtime uint64, reqFh uint64) (gofuse.Status, gofuse.AttrOut) {
		in := &gofuse.SetAttrIn{
			SetAttrInCommon: gofuse.SetAttrInCommon{
				InHeader: gofuse.InHeader{NodeId: uint64(entry.Inode)},
				Valid:    valid,
				Fh:       reqFh,
				Mode:     mode,
				Owner:    gofuse.Owner{Uid: uid, Gid: gid},
				Atime:    atime,
				Mtime:    mtime,
			},
		}
		var out gofuse.AttrOut
		return fs.SetAttr(nil, in, &out), out
	}

	// Kernel fuse_flush_times() on fsync/writeback sends FATTR_MTIME|FATTR_CTIME|FATTR_FH.
	if code, out := callSetAttr(gofuse.FATTR_MTIME|gofuse.FATTR_CTIME|gofuse.FATTR_FH, 0, 0, 0, 0, 2500, fh); code != 0 {
		t.Fatalf("append-only writeback flush (new mtime): got %v, want OK", code)
	} else if out.Attr.Mtime != 2500 {
		t.Fatalf("append-only writeback flush mtime = %d, want 2500", out.Attr.Mtime)
	}
	if code, _ := callSetAttr(gofuse.FATTR_MTIME|gofuse.FATTR_CTIME|gofuse.FATTR_FH, 0, 0, 0, 0, 2500, fh); code != 0 {
		t.Fatalf("append-only writeback flush (unchanged mtime): got %v, want OK", code)
	}
	// Under writeback_cache (trust_local_cmtime), utimensat(NULL) sends FATTR_ATIME|FATTR_ATIME_NOW|FATTR_MTIME|FATTR_CTIME.
	if code, _ := callSetAttr(gofuse.FATTR_ATIME|gofuse.FATTR_ATIME_NOW|gofuse.FATTR_MTIME|gofuse.FATTR_CTIME, 0, 0, 0, 2500, 2600, 0); code != 0 {
		t.Fatalf("append-only writeback touch(NULL): got %v, want OK", code)
	}

	// Explicit attribute changes must still be rejected even when FATTR_CTIME is set.
	for _, tc := range []struct {
		name  string
		valid uint32
		mode  uint32
		uid   uint32
		gid   uint32
		atime uint64
		mtime uint64
	}{
		{"chmod with ctime", gofuse.FATTR_MODE | gofuse.FATTR_CTIME, 0600, 0, 0, 0, 0},
		{"chown with ctime", gofuse.FATTR_UID | gofuse.FATTR_GID | gofuse.FATTR_CTIME, 0, 1000, 1000, 0, 0},
		{"explicit utimes with ctime", gofuse.FATTR_ATIME | gofuse.FATTR_MTIME | gofuse.FATTR_CTIME, 0, 0, 0, 3000, 4000},
		{"explicit mtime without ctime", gofuse.FATTR_MTIME, 0, 0, 0, 0, 4000},
		{"atime-now only with ctime", gofuse.FATTR_ATIME | gofuse.FATTR_ATIME_NOW | gofuse.FATTR_CTIME, 0, 0, 0, 3000, 0},
	} {
		if code, _ := callSetAttr(tc.valid, tc.mode, tc.uid, tc.gid, tc.atime, tc.mtime, 0); code != gofuse.EPERM {
			t.Fatalf("append-only %s: got %v, want EPERM", tc.name, code)
		}
	}

	// Immutable files must still reject FATTR_MTIME|FATTR_CTIME|FATTR_FH.
	if st := m.SetAttr(meta.Background(), entry.Inode, meta.SetAttrFlag, 0, &meta.Attr{Flags: meta.FlagImmutable}); st != 0 {
		t.Fatalf("set FlagImmutable: %s", st)
	}
	if code, _ := callSetAttr(gofuse.FATTR_MTIME|gofuse.FATTR_CTIME|gofuse.FATTR_FH, 0, 0, 0, 0, 5000, fh); code != gofuse.EPERM {
		t.Fatalf("immutable flush: got %v, want EPERM", code)
	}

	// Without writeback_cache (and under default_permissions + root where ctx.CheckPermission() is false):
	// 1. FATTR_MTIME|FATTR_CTIME must be rejected on append-only files.
	// 2. Rejected explicit mtime updates must not leak into pending buffered writes.
	if st := m.SetAttr(meta.Background(), entry.Inode, meta.SetAttrFlag, 0, &meta.Attr{Flags: meta.FlagAppend}); st != 0 {
		t.Fatalf("restore FlagAppend: %s", st)
	}
	conf.FuseOpts.EnableWriteback = false
	conf.NonDefaultPermission = false

	if code, _ := callSetAttr(gofuse.FATTR_MTIME|gofuse.FATTR_CTIME, 0, 0, 0, 0, 1234, 0); code != gofuse.EPERM {
		t.Fatalf("non-writeback append-only mtime+ctime: got %v, want EPERM", code)
	}
	if st := v.Write(rootCtx, entry.Inode, []byte("hello"), 0, fh); st != 0 {
		t.Fatalf("buffered append write: %s", st)
	}
	if code, _ := callSetAttr(gofuse.FATTR_MTIME, 0, 0, 0, 0, 1234, 0); code != gofuse.EPERM {
		t.Fatalf("default_permissions root explicit mtime with pending write: got %v, want EPERM", code)
	}
	if st := v.Flush(rootCtx, entry.Inode, fh, 0); st != 0 {
		t.Fatalf("flush pending append write: %s", st)
	}
	var got meta.Attr
	if st := m.GetAttr(meta.Background(), entry.Inode, &got); st != 0 {
		t.Fatalf("getattr after flush: %s", st)
	}
	if got.Mtime == 1234 {
		t.Fatalf("rejected mtime 1234 leaked into flushed write: %+v", got)
	}
}
