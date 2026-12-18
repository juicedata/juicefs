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

//
//mutate:disable
//nolint:errcheck
package meta

import (
	"bytes"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

func testBatchClone(t *testing.T, m Meta) {
	ctx := Background()

	// create source directory with mixed entry types
	var srcDir Ino
	if st := m.Mkdir(ctx, RootInode, "batchSrc", 0755, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir batchSrc: %s", st)
	}

	// file with data
	var file1 Ino
	if st := m.Mknod(ctx, srcDir, "file1", TypeFile, 0644, 022, 0, "", &file1, nil); st != 0 {
		t.Fatalf("mknod file1: %s", st)
	}
	var sliceId1 uint64
	if st := m.NewSlice(ctx, &sliceId1); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	if st := m.Write(ctx, file1, 0, 0, Slice{sliceId1, 1024, 0, 1024}, time.Now()); st != 0 {
		t.Fatalf("write file1: %s", st)
	}
	if st := m.SetXattr(ctx, file1, "user.tag", []byte("hello"), XattrCreateOrReplace); st != 0 {
		t.Fatalf("setxattr file1: %s", st)
	}

	// empty file
	var file2 Ino
	if st := m.Mknod(ctx, srcDir, "file2", TypeFile, 0644, 022, 0, "", &file2, nil); st != 0 {
		t.Fatalf("mknod file2: %s", st)
	}

	// symlink
	var sym1 Ino
	if st := m.Symlink(ctx, srcDir, "sym1", "/tmp/target", &sym1, nil); st != 0 {
		t.Fatalf("symlink sym1: %s", st)
	}

	special := []struct {
		name string
		typ  uint8
		rdev uint32
	}{
		{"fifo", TypeFIFO, 0},
		{"socket", TypeSocket, 0},
		{"block", TypeBlockDev, 0x801},
		{"char", TypeCharDev, 0x103},
	}
	for _, node := range special {
		if st := m.Mknod(ctx, srcDir, node.name, node.typ, 0644, 022, node.rdev, "", nil, nil); st != 0 {
			t.Fatalf("mknod %s: %s", node.name, st)
		}
	}

	// create destination directory
	var dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "batchDst", 0755, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir batchDst: %s", st)
	}

	// read source entries
	var srcEntries []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &srcEntries); st != 0 {
		t.Fatalf("readdir batchSrc: %s", st)
	}
	// filter out . and ..
	var nonDirEntries []*Entry
	for _, e := range srcEntries {
		name := string(e.Name)
		if name == "." || name == ".." {
			continue
		}
		nonDirEntries = append(nonDirEntries, e)
	}

	// --- test 1: successful batch clone ---
	var count uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, nonDirEntries, 0, 022, &count)

	if st != 0 {
		t.Fatalf("BatchClone: %s", st)
	}
	if count != uint64(len(nonDirEntries)) {
		t.Fatalf("BatchClone count: got %d, want %d", count, len(nonDirEntries))
	}

	// verify cloned entries exist
	var dstEntries []*Entry
	if st := m.Readdir(ctx, dstDir, 1, &dstEntries); st != 0 {
		t.Fatalf("readdir batchDst: %s", st)
	}
	dstMap := make(map[string]*Entry)
	for _, e := range dstEntries {
		name := string(e.Name)
		if name != "." && name != ".." {
			dstMap[name] = e
		}
	}
	if len(dstMap) != len(nonDirEntries) {
		t.Fatalf("cloned entry count: got %d, want %d", len(dstMap), len(nonDirEntries))
	}
	for _, node := range special {
		e := dstMap[node.name]
		if e == nil {
			t.Fatalf("%s not cloned", node.name)
		}
		if e.Attr.Typ != node.typ || e.Attr.Rdev != node.rdev {
			t.Errorf("%s: got type %d rdev %d, want type %d rdev %d", node.name, e.Attr.Typ, e.Attr.Rdev, node.typ, node.rdev)
		}
	}

	// verify file1 clone: data, xattr
	if e, ok := dstMap["file1"]; !ok {
		t.Fatalf("file1 not cloned")
	} else {
		if e.Attr.Typ != TypeFile {
			t.Fatalf("file1 type: got %d, want %d", e.Attr.Typ, TypeFile)
		}
		var slices []Slice
		if st := m.Read(ctx, e.Inode, 0, &slices); st != 0 {
			t.Fatalf("read cloned file1: %s", st)
		}
		if len(slices) == 0 {
			t.Fatal("cloned file1 has no slices")
		}
		var val []byte
		if st := m.GetXattr(ctx, e.Inode, "user.tag", &val); st != 0 {
			t.Fatalf("getxattr cloned file1: %s", st)
		}
		if string(val) != "hello" {
			t.Fatalf("xattr value: got %q, want %q", val, "hello")
		}
	}

	// verify sym1 clone: target
	if e, ok := dstMap["sym1"]; !ok {
		t.Fatalf("sym1 not cloned")
	} else {
		var target []byte
		if st := m.ReadLink(ctx, e.Inode, &target); st != 0 {
			t.Fatalf("readlink cloned sym1: %s", st)
		}
		if string(target) != "/tmp/target" {
			t.Fatalf("symlink target: got %q, want %q", target, "/tmp/target")
		}
	}

	// verify file2 clone: empty file
	if e, ok := dstMap["file2"]; !ok {
		t.Fatalf("file2 not cloned")
	} else {
		if e.Attr.Typ != TypeFile {
			t.Fatalf("file2 type: got %d, want %d", e.Attr.Typ, TypeFile)
		}
		if e.Attr.Length != 0 {
			t.Fatalf("file2 length: got %d, want 0", e.Attr.Length)
		}
	}

	// --- test 2: duplicate entry names (EEXIST) ---
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, dstDir, nonDirEntries, 0, 022, &count)
	if st != syscall.EEXIST {
		t.Fatalf("BatchClone duplicate: got %s, want EEXIST", st)
	}

	// --- test 3: dst parent doesn't exist ---
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, 999999, nonDirEntries, 0, 022, &count)
	if st != syscall.ENOENT {
		t.Fatalf("BatchClone non-existent dst: got %s, want ENOENT", st)
	}

	// --- test 4: dst parent is a file, not directory ---
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, file1, nonDirEntries, 0, 022, &count)
	if st != syscall.ENOTDIR {
		t.Fatalf("BatchClone file as dst: got %s, want ENOTDIR", st)
	}

	// --- test 5: dst parent is immutable ---
	var immDir Ino
	if st := m.Mkdir(ctx, RootInode, "batchImm", 0755, 022, 0, &immDir, nil); st != 0 {
		t.Fatalf("mkdir batchImm: %s", st)
	}
	if st := m.SetAttr(ctx, immDir, SetAttrFlag, 0, &Attr{Flags: FlagImmutable}); st != 0 {
		t.Fatalf("setattr immutable: %s", st)
	}
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, immDir, nonDirEntries, 0, 022, &count)
	if st != syscall.EPERM {
		t.Fatalf("BatchClone immutable dst: got %s, want EPERM", st)
	}
	// clean up immutable flag
	if st := m.SetAttr(ctx, immDir, SetAttrFlag, 0, &Attr{Flags: 0}); st != 0 {
		t.Fatalf("clear immutable: %s", st)
	}
	m.Remove(ctx, RootInode, "batchImm", false, RmrDefaultThreads, nil)

	// --- test 6: empty entries ---
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, dstDir, nil, 0, 022, &count)
	if st != 0 {
		t.Fatalf("BatchClone empty: %s", st)
	}
	if count != 0 {
		t.Fatalf("BatchClone empty count: got %d, want 0", count)
	}

	// --- test 7: preserve attr mode ---
	var dstDir2 Ino
	if st := m.Mkdir(ctx, RootInode, "batchDst2", 0755, 022, 0, &dstDir2, nil); st != 0 {
		t.Fatalf("mkdir batchDst2: %s", st)
	}
	count = 0
	st = m.getBase().BatchClone(ctx, srcDir, dstDir2, nonDirEntries, CLONE_MODE_PRESERVE_ATTR, 022, &count)
	if st != 0 {
		t.Fatalf("BatchClone preserve: %s", st)
	}
	// verify preserved attrs match source
	var dstEntries2 []*Entry
	if st := m.Readdir(ctx, dstDir2, 1, &dstEntries2); st != 0 {
		t.Fatalf("readdir batchDst2: %s", st)
	}
	srcMap := make(map[string]*Entry)
	for _, e := range nonDirEntries {
		srcMap[string(e.Name)] = e
	}
	for _, de := range dstEntries2 {
		name := string(de.Name)
		if name == "." || name == ".." {
			continue
		}
		se, ok := srcMap[name]
		if !ok {
			t.Fatalf("unexpected entry %q in batchDst2", name)
		}
		if de.Attr.Mode != se.Attr.Mode {
			t.Fatalf("preserve mode mismatch for %s: got %o, want %o", name, de.Attr.Mode, se.Attr.Mode)
		}
	}

	// --- test 8: directory clone quota accounting and cleanup ---
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()
	var subDir, subFile, quotaDst Ino
	var attr Attr
	if st := m.Mkdir(ctx, srcDir, "sub", 0755, 022, 0, &subDir, nil); st != 0 {
		t.Fatalf("mkdir sub: %s", st)
	}
	if st := m.Create(ctx, subDir, "file3", 0644, 022, 0, &subFile, &attr); st != 0 {
		t.Fatalf("create file3: %s", st)
	}
	if st := m.Truncate(ctx, subFile, 0, 1<<20, &attr, false); st != 0 {
		t.Fatalf("truncate file3: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "batchQuotaDst", 0755, 022, 0, &quotaDst, nil); st != 0 {
		t.Fatalf("mkdir batchQuotaDst: %s", st)
	}
	p := "/batchQuotaDst"
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 1 << 30, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set %s: %s", p, err)
	}
	m.getBase().loadQuotas()
	checkUsage := func(what string, space, inodes int64) {
		t.Helper()
		m.FlushSession()
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, p, DirQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get %s: %s", p, err)
		}
		if q := qs[p]; q.UsedSpace != space || q.UsedInodes != inodes {
			t.Fatalf("quota of %s %s: used %d bytes and %d inodes, expect %d and %d", p, what, q.UsedSpace, q.UsedInodes, space, inodes)
		}
	}

	count = 0
	var total uint64
	if st := m.Clone(ctx, RootInode, srcDir, quotaDst, "c", 0, 022, CLONE_DEFAULT_CONCURRENCY, &count, &total); st != 0 {
		t.Fatalf("clone: %s", st)
	}
	var cloned Ino
	if st := m.Lookup(ctx, quotaDst, "c", &cloned, &attr, false); st != 0 {
		t.Fatalf("lookup c: %s", st)
	}
	var sum Summary
	if st := m.GetSummary(ctx, cloned, &sum, true, true); st != 0 {
		t.Fatalf("summary of c: %s", st)
	}
	checkUsage("after the clone", int64(sum.Size), int64(sum.Dirs+sum.Files))
	if st := m.Remove(ctx, quotaDst, "c", true, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("remove c: %s", st)
	}
	checkUsage("after removing the clone", 0, 0)

	// An interrupted clone leaves the copied tree detached from its parent.
	count = 0
	var detached Ino
	if st := m.getBase().cloneEntry(ctx, srcDir, quotaDst, "d", &detached, 0, 022, &count, true, make(chan struct{}, 4)); st != 0 {
		t.Fatalf("clone entry: %s", st)
	}
	m.CleanupDetachedNodesBefore(ctx, time.Now().Add(time.Minute), nil)
	checkUsage("after removing the detached tree", 0, 0)
	if st := m.Remove(ctx, RootInode, "batchQuotaDst", true, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("remove batchQuotaDst: %s", st)
	}

	// cleanup
	m.Remove(ctx, RootInode, "batchSrc", false, RmrDefaultThreads, nil)
	m.Remove(ctx, RootInode, "batchDst", false, RmrDefaultThreads, nil)
	m.Remove(ctx, RootInode, "batchDst2", false, RmrDefaultThreads, nil)
}

// testBatchCloneFailure clones entries of all types, the last one is not readable. Redis has cloned the others
// in an earlier transaction then, as "a" and "b" have more than 1000 chunks together; the other engines clone
// nothing. The usage must match, and removing the cloned entries must bring it back.
func testBatchCloneFailure(t *testing.T, m Meta) {
	ctx, base := Background(), m.getBase()
	format := base.getFormat()
	defer func(enabled bool) { format.UserGroupQuota = enabled }(format.UserGroupQuota)
	format.UserGroupQuota = true

	const uid, gid, length = 5001, 5002, 40 << 30
	user := NewContext(1, uid, []uint32{gid})
	var src, quotaDir, dst Ino
	if st := m.Mkdir(ctx, RootInode, "failedBatchSrc", 0755, 0, 0, &src, nil); st != 0 {
		t.Fatalf("mkdir src: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "failedBatchQuota", 0777, 0, 0, &quotaDir, nil); st != 0 {
		t.Fatalf("mkdir quota: %s", st)
	}
	if st := m.Mkdir(user, quotaDir, "dst", 0755, 0, 0, &dst, nil); st != 0 {
		t.Fatalf("mkdir dst: %s", st)
	}
	var entries []*Entry
	for _, c := range []struct {
		name string
		typ  uint8
		mode uint16
	}{
		{"a", TypeFile, 0644},
		{"fifo", TypeFIFO, 0644},
		{"socket", TypeSocket, 0644},
		{"block", TypeBlockDev, 0644},
		{"char", TypeCharDev, 0644},
		{"symlink", TypeSymlink, 0644},
		{"b", TypeFile, 0600},
	} {
		e := &Entry{Name: []byte(c.name), Attr: &Attr{}}
		if st := m.Mknod(ctx, src, c.name, c.typ, c.mode, 0, 0, "a", &e.Inode, e.Attr); st != 0 {
			t.Fatalf("mknod %s: %s", c.name, st)
		}
		if c.typ == TypeFile {
			if st := m.Truncate(ctx, e.Inode, 0, length, e.Attr, false); st != 0 {
				t.Fatalf("truncate %s: %s", c.name, st)
			}
		}
		entries = append(entries, e)
	}
	quotas := map[uint32]uint64{DirQuotaType: uint64(quotaDir), UserQuotaType: uid, GroupQuotaType: gid}
	for qtype, key := range quotas {
		if _, err := base.en.doSetQuota(ctx, qtype, key, &Quota{MaxSpace: -1, MaxInodes: -1}); err != nil {
			t.Fatalf("set quota: %s", err)
		}
	}
	base.loadQuotas()

	type usage struct{ stat, dir, user, group, volume dirStat }
	getUsage := func() usage {
		t.Helper()
		base.doFlushDirStat()
		base.doFlushQuotas()
		base.doFlushStats()
		stat, st := base.en.doGetDirStat(ctx, dst, false)
		if st != 0 || stat == nil {
			t.Fatalf("get dir stat: %+v, %s", stat, st)
		}
		dirs, users, groups, err := base.en.doLoadQuotas(ctx)
		if err != nil {
			t.Fatalf("load quotas: %s", err)
		}
		u := usage{stat: *stat}
		for q, d := range map[*Quota]*dirStat{dirs[uint64(quotaDir)]: &u.dir, users[uid]: &u.user, groups[gid]: &u.group} {
			d.space, d.inodes = q.UsedSpace, q.UsedInodes
		}
		if u.volume.space, err = base.en.getCounter(usedSpace); err != nil {
			t.Fatalf("get used space: %s", err)
		}
		if u.volume.inodes, err = base.en.getCounter(totalInodes); err != nil {
			t.Fatalf("get total inodes: %s", err)
		}
		return u
	}

	before := getUsage()
	expect := before
	var cloned, count uint64
	if _, ok := m.(*redisMeta); ok {
		cloned = 6
		expect.stat.length += length
		for _, d := range []*dirStat{&expect.stat, &expect.dir, &expect.user, &expect.group, &expect.volume} {
			d.space += length + 5*align4K(0)
			d.inodes += 6
		}
	}
	if st := base.BatchClone(user, src, dst, entries, 0, 022, &count); st != syscall.EACCES {
		t.Fatalf("batch clone: got %s, want %s", st, syscall.EACCES)
	}
	if count != cloned {
		t.Errorf("cloned entries: got %d, want %d", count, cloned)
	}
	if got := getUsage(); got != expect {
		t.Errorf("usage after the failure:\n got %+v\nwant %+v", got, expect)
	}
	// as the cleanup of a failed clone does
	if st := base.emptyDir(user, dst, true, nil, make(chan int, 1)); st != 0 {
		t.Fatalf("empty dst: %s", st)
	}
	if got := getUsage(); got != before {
		t.Errorf("usage after the cleanup:\n got %+v\nwant %+v", got, before)
	}

	for qtype, key := range quotas {
		if err := base.en.doDelQuota(ctx, qtype, key); err != nil {
			t.Fatalf("delete quota: %s", err)
		}
	}
	base.loadQuotas()
	for _, name := range []string{"failedBatchSrc", "failedBatchQuota"} {
		if st := m.Remove(ctx, RootInode, name, true, RmrDefaultThreads, nil); st != 0 {
			t.Fatalf("remove %s: %s", name, st)
		}
	}
}

type failingAttachEngine struct {
	engine
	top, sub Ino
}

func (e *failingAttachEngine) doAttachDirNode(ctx Context, parent Ino, dstIno Ino, name string) syscall.Errno {
	e.top = dstIno
	var attr Attr
	if st := e.engine.doLookup(ctx, dstIno, "sub", &e.sub, &attr); st != 0 {
		return st
	}
	return syscall.EIO
}

func testClone(t *testing.T, m Meta) {
	// $ tree cloneDir
	// .
	// ├── dir
	// └── dir1
	//    ├── dir2
	//    │ ├── dir3
	//    │ │ └── file3
	//    │ ├── file2
	//    │ └── file2Hardlink
	//    ├── file1
	//    └── file1Symlink -> file1
	var cloneDir Ino
	if eno := m.Mkdir(Background(), RootInode, "cloneDir", 0777, 022, 0, &cloneDir, nil); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	var dir1 Ino
	if eno := m.Mkdir(Background(), cloneDir, "dir1", 0777, 022, 0, &dir1, nil); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	var dir Ino
	if eno := m.Mkdir(Background(), cloneDir, "dir", 0777, 022, 0, &dir, nil); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	var dir2 Ino
	if eno := m.Mkdir(Background(), dir1, "dir2", 0777, 022, 0, &dir2, nil); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	var dir3 Ino
	if eno := m.Mkdir(Background(), dir2, "dir3", 0777, 022, 0, &dir3, nil); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	var file1 Ino
	if eno := m.Mknod(Background(), dir1, "file1", TypeFile, 0777, 022, 0, "", &file1, nil); eno != 0 {
		t.Fatalf("mknod: %s", eno)
	}
	var sliceId uint64
	if st := m.NewSlice(Background(), &sliceId); st != 0 {
		t.Fatalf("new chunk: %s", st)
	}
	if st := m.Write(Background(), file1, 0, 0, Slice{sliceId, 67108864, 0, 67108864}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}

	var file2 Ino
	if eno := m.Mknod(Background(), dir2, "file2", TypeFile, 0777, 022, 0, "", &file2, nil); eno != 0 {
		t.Fatalf("mknod: %s", eno)
	}
	var sliceId2 uint64
	if st := m.NewSlice(Background(), &sliceId2); st != 0 {
		t.Fatalf("new chunk: %s", st)
	}
	if st := m.Write(Background(), file2, 0, 0, Slice{sliceId2, 67108863, 0, 67108863}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	var file3 Ino
	if eno := m.Mknod(Background(), dir3, "file3", TypeFile, 0777, 022, 0, "", &file3, nil); eno != 0 {
		t.Fatalf("mknod: %s", eno)
	}
	if eno := m.Fallocate(Background(), file3, 0, 0, 67108864, nil); eno != 0 {
		t.Fatalf("fallocate: %s", eno)
	}

	if eno := m.SetXattr(Background(), file1, "name", []byte("juicefs"), XattrCreateOrReplace); eno != 0 {
		t.Fatalf("setxattr: %s", eno)
	}
	if eno := m.SetXattr(Background(), file1, "name2", []byte("juicefs2"), XattrCreateOrReplace); eno != 0 {
		t.Fatalf("setxattr: %s", eno)
	}

	if eno := m.SetXattr(Background(), dir1, "name", []byte("juicefs"), XattrCreateOrReplace); eno != 0 {
		t.Fatalf("setxattr: %s", eno)
	}
	if eno := m.SetXattr(Background(), dir1, "name2", []byte("juicefs2"), XattrCreateOrReplace); eno != 0 {
		t.Fatalf("setxattr: %s", eno)
	}

	var file1Symlink Ino
	if eno := m.Symlink(Background(), dir1, "file1Symlink", "file1", &file1Symlink, nil); eno != 0 {
		t.Fatalf("symlink: %s", eno)
	}
	if eno := m.Link(Background(), file2, dir2, "file2Hardlink", nil); eno != 0 {
		t.Fatalf("hardlink: %s", eno)
	}

	t.Run("CloneParentDirStat", func(t *testing.T) {
		m.FlushSession()
		for _, tc := range []struct {
			name   string
			parent Ino
			inode  Ino
			length int64
			space  int64
		}{
			{"directory", cloneDir, dir1, 0, align4K(0)},
			{"file", dir1, file1, 67108864, align4K(67108864)},
			{"symlink", dir1, file1Symlink, 0, align4K(0)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var count, total uint64
				if st := m.Clone(Background(), tc.parent, tc.inode, dir, tc.name, 0, 022, 4, &count, &total); st != 0 {
					t.Fatalf("clone: %s", st)
				}
				if err := waitCheckResult(m, dirStat{tc.length, tc.space, 1}, func() (*dirStat, syscall.Errno) {
					return m.GetDirStat(Background(), dir)
				}); err != nil {
					t.Errorf("parent stat after clone: %s", err)
				}
				if st := m.Remove(Background(), dir, tc.name, true, RmrDefaultThreads, nil); st != 0 {
					t.Fatalf("remove clone: %s", st)
				}
				if err := waitCheckResult(m, dirStat{}, func() (*dirStat, syscall.Errno) {
					return m.GetDirStat(Background(), dir)
				}); err != nil {
					t.Errorf("parent stat after removing clone: %s", err)
				}
			})
		}
	})

	t.Run("ClonedDirStat", func(t *testing.T) {
		// $ tree cloneStatSrc
		// .
		// ├── empty
		// ├── file
		// ├── sub
		// │   ├── empty
		// │   └── file
		// └── symlink -> file
		ctx := Background()
		base := m.getBase()
		var src, dst, sub, ino Ino
		if st := m.Mkdir(ctx, RootInode, "cloneStatSrc", 0777, 022, 0, &src, nil); st != 0 {
			t.Fatalf("mkdir: %s", st)
		}
		if st := m.Mkdir(ctx, RootInode, "cloneStatDst", 0777, 022, 0, &dst, nil); st != 0 {
			t.Fatalf("mkdir: %s", st)
		}
		if st := m.Mkdir(ctx, src, "empty", 0777, 022, 0, &ino, nil); st != 0 {
			t.Fatalf("mkdir: %s", st)
		}
		if st := m.Mkdir(ctx, src, "sub", 0777, 022, 0, &sub, nil); st != 0 {
			t.Fatalf("mkdir: %s", st)
		}
		if st := m.Mknod(ctx, sub, "empty", TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod: %s", st)
		}
		for _, f := range []struct {
			parent Ino
			size   uint64
		}{{src, 5000}, {sub, 10000}} {
			if st := m.Mknod(ctx, f.parent, "file", TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
				t.Fatalf("mknod: %s", st)
			}
			if st := m.Fallocate(ctx, ino, 0, 0, f.size, nil); st != 0 {
				t.Fatalf("fallocate: %s", st)
			}
		}
		if st := m.Symlink(ctx, src, "symlink", "file", &ino, nil); st != 0 {
			t.Fatalf("symlink: %s", st)
		}
		base.doFlushDirStat()
		// The persisted stats of the source may miss updates, e.g. those pending in another client.
		if err := base.en.doUpdateDirStat(ctx, map[Ino]dirStat{src: {100, 4096, 1}, sub: {100, 4096, 1}}); err != nil {
			t.Fatalf("update dir stat: %s", err)
		}

		checkStat := func(ino Ino, expect *dirStat) {
			t.Helper()
			stat, st := base.en.doGetDirStat(ctx, ino, false)
			if st != 0 || (stat == nil) != (expect == nil) || stat != nil && *stat != *expect {
				t.Fatalf("dir stat of %d: expect %+v, got %+v (%s)", ino, expect, stat, st)
			}
		}
		var count, total uint64
		if st := m.Clone(ctx, RootInode, src, dst, "clone", 0, 022, 4, &count, &total); st != 0 {
			t.Fatalf("clone: %s", st)
		}
		base.doFlushDirStat()
		var clone, cloneEmpty, cloneSub Ino
		var attr Attr
		for _, e := range []struct {
			parent *Ino
			name   string
			ino    *Ino
		}{{&dst, "clone", &clone}, {&clone, "empty", &cloneEmpty}, {&clone, "sub", &cloneSub}} {
			if st := m.Lookup(ctx, *e.parent, e.name, e.ino, &attr, false); st != 0 {
				t.Fatalf("lookup %s: %s", e.name, st)
			}
		}
		checkStat(dst, &dirStat{0, align4K(0), 1})
		checkStat(clone, &dirStat{5000, align4K(5000) + 3*align4K(0), 4})
		checkStat(cloneEmpty, &dirStat{})
		checkStat(cloneSub, &dirStat{10000, align4K(10000) + align4K(0), 2})
		var fast, strict Summary
		if st := m.GetSummary(ctx, clone, &fast, true, false); st != 0 {
			t.Fatalf("summary: %s", st)
		}
		if st := m.GetSummary(ctx, clone, &strict, true, true); st != 0 {
			t.Fatalf("strict summary: %s", st)
		}
		if fast != strict {
			t.Fatalf("summary %+v != strict summary %+v", fast, strict)
		}
		if st := m.Remove(ctx, dst, "clone", true, RmrDefaultThreads, nil); st != 0 {
			t.Fatalf("remove clone: %s", st)
		}
		base.doFlushDirStat()
		checkStat(dst, &dirStat{})

		// a failed clone leaves no stats behind
		failing := &failingAttachEngine{engine: base.en}
		base.en = failing
		st := m.Clone(ctx, RootInode, src, dst, "failed", 0, 022, 4, &count, &total)
		base.en = failing.engine
		if st != syscall.EIO {
			t.Fatalf("clone with failed attach: %s", st)
		}
		base.doFlushDirStat()
		checkStat(dst, &dirStat{})
		checkStat(failing.top, nil)
		checkStat(failing.sub, nil)

		for _, name := range []string{"cloneStatSrc", "cloneStatDst"} {
			if st := m.Remove(ctx, RootInode, name, true, RmrDefaultThreads, nil); st != 0 {
				t.Fatalf("remove %s: %s", name, st)
			}
		}
	})

	var attr Attr
	attr.Mtime = 1
	m.SetAttr(Background(), cloneDir, SetAttrMtime, 0, &attr)
	var totalspace, availspace, iused, iavail, space, iused2 uint64
	m.StatFS(Background(), RootInode, &totalspace, &availspace, &iused, &iavail)
	space = totalspace - availspace
	iused2 = iused

	cloneDstName := "cloneDir1"
	var count, total uint64
	var cmode uint8
	cmode |= CLONE_MODE_PRESERVE_ATTR
	if eno := m.Clone(Background(), cloneDir, dir1, cloneDir, cloneDstName, cmode, 022, 4, &count, &total); eno != 0 {
		t.Fatalf("clone: %s", eno)
	}
	var entries1 []*Entry
	if eno := m.Readdir(Background(), cloneDir, 1, &entries1); eno != 0 {
		t.Fatalf("readdir: %s", eno)
	}

	if len(entries1) != 5 {
		t.Fatalf("clone dst dir not found or name not correct")
	}
	var idx int
	for i, ent := range entries1 {
		if string(ent.Name) == cloneDstName {
			idx = i
			break
		}
	}
	if idx == 0 {
		t.Fatalf("clone dst dir not found or name not correct")
	}
	cloneDstIno := entries1[idx].Inode
	cloneDstAttr := entries1[idx].Attr
	if cloneDstAttr.Mode != 0755 {
		t.Fatalf("mode should be 0755 %o", cloneDstAttr.Mode)
	}
	// check dst parent dir nlink
	var rootAttr Attr
	if eno := m.GetAttr(Background(), cloneDir, &rootAttr); eno != 0 {
		t.Fatalf("get rootAttr: %s", eno)
	}
	if rootAttr.Nlink != 5 {
		t.Fatalf("rootDir nlink not correct,nlink: %d", rootAttr.Nlink)
	}
	if rootAttr.Mtime == 1 {
		t.Fatalf("mtime of rootDir is not updated")
	}
	m.StatFS(Background(), cloneDir, &totalspace, &availspace, &iused, &iavail)
	if totalspace-availspace-space != 268451840 {
		time.Sleep(time.Second * 2)
		m.StatFS(Background(), cloneDir, &totalspace, &availspace, &iused, &iavail)
		if totalspace-availspace-space != 268451840 {
			t.Logf("warning: added space: %d", totalspace-availspace-space)
		}
	}
	if iused-iused2 != 8 {
		t.Fatalf("added inodes: %d", iused-iused2)
	}
	if eno := m.Clone(Background(), RootInode, dir1, cloneDir, "no_preserve", 0, 022, 4, &count, &total); eno != 0 {
		t.Fatalf("clone: %s", eno)
	}
	var d2 Ino
	var noPreserveAttr = new(Attr)
	m.Lookup(Background(), cloneDir, "no_preserve", &d2, noPreserveAttr, true)
	var cloneSrcAttr = new(Attr)
	m.GetAttr(Background(), dir1, cloneSrcAttr)
	if noPreserveAttr.Mtimensec == cloneSrcAttr.Mtimensec {
		t.Fatalf("clone: should not preserve mtime")
	}
	if eno := m.Remove(Background(), cloneDir, "no_preserve", false, RmrDefaultThreads, nil); eno != 0 {
		t.Fatalf("Rmdir: %s", eno)
	}
	// check attr
	var removedItem []interface{}
	checkEntryTree(t, m, dir1, cloneDstIno, func(srcEntry, dstEntry *Entry, dstIno Ino) {
		checkEntry(t, m, srcEntry, dstEntry, dstIno)

		switch m := m.(type) {
		case *redisMeta:
			removedItem = append(removedItem, m.inodeKey(dstEntry.Inode), m.entryKey(dstEntry.Inode), m.xattrKey(dstEntry.Inode), m.symKey(dstEntry.Inode))
		case *dbMeta:
			removedItem = append(removedItem, &node{Inode: dstEntry.Inode}, &edge{Inode: dstEntry.Inode, Parent: dstEntry.Attr.Parent}, &xattr{Inode: dstEntry.Inode}, &symlink{Inode: dstEntry.Inode})
		case *kvMeta:
			removedItem = append(removedItem, m.inodeKey(dstEntry.Inode), m.entryKey(dstEntry.Attr.Parent, string(dstEntry.Name)), m.symKey(dstEntry.Inode))
		}
	})
	// check slice ref after clone
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		t.Fatalf("should not delete slice")
		return nil
	})
	if eno := m.Remove(Background(), cloneDir, "dir1", false, RmrDefaultThreads, nil); eno != 0 {
		t.Fatalf("Rmdir: %s", eno)
	}

	var sli1del, sli2del bool
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		if args[0].(uint64) == sliceId {
			sli1del = true
		}
		if args[0].(uint64) == sliceId2 {
			sli2del = true
		}
		return nil
	})
	// check remove tree
	var dNode1, dNode2, dNode3, dNode4 Ino = 101, 102, 103, 104
	switch m := m.(type) {
	case *redisMeta:
		// del edge first
		if err := m.rdb.HDel(Background(), m.entryKey(cloneDstAttr.Parent), cloneDstName).Err(); err != nil {
			t.Fatalf("del edge error: %v", err)
		}
		// check remove tree
		if eno := m.doCleanupDetachedNode(Background(), cloneDstIno); eno != 0 {
			t.Fatalf("remove tree error rootInode: %v", cloneDstIno)
		}
		removedKeysStr := make([]string, len(removedItem))
		for i, key := range removedItem {
			removedKeysStr[i] = key.(string)
		}
		removedKeysStr = append(removedKeysStr, m.detachedNodes())
		if exists := m.rdb.Exists(Background(), removedKeysStr...).Val(); exists != 0 {
			t.Fatalf("has keys not removed: %v", removedItem)
		}
		// check detached node
		m.rdb.ZAdd(Background(), m.detachedNodes(), redis.Z{Member: dNode1.String(), Score: float64(time.Now().Add(-1 * time.Minute).Unix())}).Err()
		m.rdb.ZAdd(Background(), m.detachedNodes(), redis.Z{Member: dNode2.String(), Score: float64(time.Now().Add(-5 * time.Minute).Unix())}).Err()
		m.rdb.ZAdd(Background(), m.detachedNodes(), redis.Z{Member: dNode3.String(), Score: float64(time.Now().Add(-48 * time.Hour).Unix())}).Err()
		m.rdb.ZAdd(Background(), m.detachedNodes(), redis.Z{Member: dNode4.String(), Score: float64(time.Now().Add(-48 * time.Hour).Unix())}).Err()
	case *dbMeta:
		if n, err := m.db.Delete(&edge{Parent: cloneDstAttr.Parent, Name: []byte(cloneDstName)}); err != nil || n != 1 {
			t.Fatalf("del edge error: %v", err)
		}
		// check remove tree
		if eno := m.doCleanupDetachedNode(Background(), cloneDstIno); eno != 0 {
			t.Fatalf("remove tree error rootInode: %v", cloneDstIno)
		}
		removedItem = append(removedItem, &detachedNode{Inode: cloneDstIno})
		time.Sleep(1 * time.Second)
		if exists, err := m.db.Exist(removedItem...); err != nil || exists {
			t.Fatalf("has keys not removed: %v", removedItem)
		}
		m.txn(func(s *xorm.Session) error {
			return mustInsert(s,
				&detachedNode{Inode: dNode1, Added: time.Now().Add(-1 * time.Minute).Unix()},
				&detachedNode{Inode: dNode2, Added: time.Now().Add(-5 * time.Minute).Unix()},
				&detachedNode{Inode: dNode3, Added: time.Now().Add(-48 * time.Hour).Unix()},
				&detachedNode{Inode: dNode4, Added: time.Now().Add(-48 * time.Hour).Unix()},
			)
		})
	case *kvMeta:
		// del edge first
		if err := m.deleteKeys(m.entryKey(cloneDstAttr.Parent, cloneDstName)); err != nil {
			t.Fatalf("del edge error: %v", err)
		}
		// check remove tree
		if eno := m.doCleanupDetachedNode(Background(), cloneDstIno); eno != 0 {
			t.Fatalf("remove tree error rootInode: %v", cloneDstIno)
		}
		removedItem = append(removedItem, m.detachedKey(cloneDstIno))
		m.txn(Background(), func(tx *kvTxn) error {
			for _, key := range removedItem {
				if buf := tx.get(key.([]byte)); buf != nil {
					t.Fatalf("has keys not removed: %v", removedItem)
				}
			}
			tx.set(m.detachedKey(dNode1), m.packInt64(time.Now().Add(-1*time.Minute).Unix()))
			tx.set(m.detachedKey(dNode2), m.packInt64(time.Now().Add(-5*time.Minute).Unix()))
			tx.set(m.detachedKey(dNode3), m.packInt64(time.Now().Add(-48*time.Hour).Unix()))
			tx.set(m.detachedKey(dNode4), m.packInt64(time.Now().Add(-48*time.Hour).Unix()))
			return nil
		})

	}
	time.Sleep(1 * time.Second)
	if !sli1del || !sli2del {
		t.Fatalf("slice should be deleted")
	}
	nodes := m.(engine).doFindDetachedNodes(time.Now())
	if len(nodes) != 4 {
		t.Fatalf("find detached nodes error: %v", nodes)
	}
	nodes = m.(engine).doFindDetachedNodes(time.Now().Add(-24 * time.Hour))
	if len(nodes) != 2 {
		t.Fatalf("find detached nodes error: %v", nodes)
	}
	if eno := m.Clone(Background(), RootInode, TrashInode, cloneDir, "xxx", 0, 022, 4, &count, &total); !errors.Is(eno, syscall.EPERM) {
		t.Fatalf("cloning trash files are not supported")
	}
	if eno := m.Clone(Background(), TrashInode+1, 1000, cloneDir, "xxx", 0, 022, 4, &count, &total); !errors.Is(eno, syscall.EPERM) {
		t.Fatalf("cloning files in the trash is not supported")
	}

	// cloning the mounted root of a subdir mount copies the subdir, not the volume root
	var subdir Ino
	if eno := m.Mkdir(Background(), RootInode, "cloneSubdir", 0700, 0, 0, &subdir, &attr); eno != 0 {
		t.Fatalf("mkdir: %s", eno)
	}
	if eno := m.GetAttr(Background(), RootInode, &attr); eno != 0 || attr.Mode == 0700 {
		t.Fatalf("volume root should not have mode 0700: %s %o", eno, attr.Mode)
	}
	m.chroot(subdir)
	eno := m.Clone(Background(), RootInode, RootInode, RootInode, "copy", CLONE_MODE_PRESERVE_ATTR, 0, 4, &count, &total)
	m.chroot(RootInode)
	if eno != 0 {
		t.Fatalf("clone mounted root: %s", eno)
	}
	var copyIno Ino
	if eno := m.Lookup(Background(), subdir, "copy", &copyIno, &attr, false); eno != 0 || attr.Mode != 0700 {
		t.Fatalf("clone of mounted root should have mode 0700: %s %o", eno, attr.Mode)
	}
	if eno := m.Rmdir(Background(), subdir, "copy"); eno != 0 {
		t.Fatalf("rmdir copy: %s", eno)
	}
	if eno := m.Rmdir(Background(), RootInode, "cloneSubdir"); eno != 0 {
		t.Fatalf("rmdir cloneSubdir: %s", eno)
	}

	t.Run("CloneRepeatedSlice", func(t *testing.T) {
		ctx := Background()
		var src Ino
		require.Zero(t, m.Mknod(ctx, cloneDir, "src", TypeFile, 0644, 0, 0, "", &src, nil))
		var id, copied uint64
		require.Zero(t, m.NewSlice(ctx, &id))
		const size = 100
		require.Zero(t, m.Write(ctx, src, 0, 0, Slice{Id: id, Size: size, Len: size}, time.Now()))
		require.Zero(t, m.CopyFileRange(ctx, src, 0, src, size, size, 0, &copied, nil))
		require.EqualValues(t, size, copied)

		var deleted atomic.Bool
		m.OnMsg(DeleteSlice, func(args ...interface{}) error {
			if args[0].(uint64) == id {
				deleted.Store(true)
			}
			return nil
		})
		clones := []string{"clone1", "clone2"}
		for _, name := range clones {
			var count, total uint64
			require.Zero(t, m.Clone(ctx, cloneDir, src, cloneDir, name, 0, 0, 1, &count, &total))
		}
		for _, name := range clones {
			require.Zero(t, m.Unlink(ctx, cloneDir, name, true))
		}
		// Unlink releases the file's chunks asynchronously.
		require.Eventually(t, func() bool { return len(m.getBase().maxDeleting) == 0 }, 3*time.Second, 10*time.Millisecond)
		m.WaitDeleteSlices()
		assert.False(t, deleted.Load(), "removing the clones deleted the source slice")

		require.Zero(t, m.Unlink(ctx, cloneDir, "src", true))
		require.Eventually(t, deleted.Load, 3*time.Second, 10*time.Millisecond, "removing the source should delete its slice")
	})
}

// testCloneCompactionRace compacts the source file from another client, with trash disabled, while m
// clones or copies it. onChunkRead must call fn right after m has read the chunks of src in that transaction.
func testCloneCompactionRace(t *testing.T, m, other Meta, onChunkRead func(src Ino, fn func())) {
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	if _, err := other.Load(true); err != nil {
		t.Fatalf("load format: %s", err)
	}
	var mu sync.Mutex
	deleted := make(map[uint64]bool)
	other.OnMsg(CompactChunk, func(args ...interface{}) error { return nil })
	other.OnMsg(DeleteSlice, func(args ...interface{}) error {
		mu.Lock()
		defer mu.Unlock()
		deleted[args[0].(uint64)] = true
		return nil
	})
	_, isSQL := m.(*dbMeta)

	ctx := Background()
	for _, name := range []string{"Clone", "BatchClone", "CopyFileRange"} {
		t.Run(name, func(t *testing.T) {
			// SQLite blocks the compaction if the transaction has written something before it reads the
			// chunks, as the clones do; otherwise the compaction commits first
			blocked := isSQL && name != "CopyFileRange"
			wait := 10 * time.Second
			if blocked {
				wait = time.Second
			}
			var srcDir, dstDir, src, dst Ino
			if st := m.Mkdir(ctx, RootInode, "src"+name, 0777, 022, 0, &srcDir, nil); st != 0 {
				t.Fatalf("mkdir src: %s", st)
			}
			if st := m.Mkdir(ctx, RootInode, "dst"+name, 0777, 022, 0, &dstDir, nil); st != 0 {
				t.Fatalf("mkdir dst: %s", st)
			}
			if st := m.Mknod(ctx, srcDir, "f", TypeFile, 0644, 022, 0, "", &src, nil); st != 0 {
				t.Fatalf("mknod: %s", st)
			}
			const size = 64 << 10
			for i := uint32(0); i < 4; i++ {
				var id uint64
				if st := m.NewSlice(ctx, &id); st != 0 {
					t.Fatalf("new slice: %s", st)
				}
				if st := m.Write(ctx, src, 0, i*size, Slice{Id: id, Size: size, Len: size}, time.Now()); st != 0 {
					t.Fatalf("write: %s", st)
				}
			}

			var once sync.Once
			var interleaved bool
			compacted := make(chan struct{})
			onChunkRead(src, func() {
				once.Do(func() {
					go func() {
						defer close(compacted)
						other.(compactor).compactChunk(src, 0, false, true, 0)
					}()
					select {
					case <-compacted:
						interleaved = true
					case <-time.After(wait):
					}
				})
			})
			var count, total uint64
			switch name {
			case "Clone":
				if st := m.Clone(ctx, srcDir, src, dstDir, "f", 0, 022, 1, &count, &total); st != 0 {
					t.Fatalf("clone: %s", st)
				}
			case "BatchClone":
				// the length of the first file makes Redis clone src in another transaction
				var big Ino
				if st := m.Mknod(ctx, srcDir, "big", TypeFile, 0644, 022, 0, "", &big, nil); st != 0 {
					t.Fatalf("mknod big: %s", st)
				}
				entries := []*Entry{
					{Inode: big, Name: []byte("big"), Attr: &Attr{Typ: TypeFile, Length: 1 << 40}},
					{Inode: src, Name: []byte("f"), Attr: &Attr{Typ: TypeFile}},
				}
				if st := m.getBase().BatchClone(ctx, srcDir, dstDir, entries, 0, 022, &count); st != 0 {
					t.Fatalf("batch clone: %s", st)
				}
			case "CopyFileRange":
				if st := m.Mknod(ctx, dstDir, "f", TypeFile, 0644, 022, 0, "", &dst, nil); st != 0 {
					t.Fatalf("mknod dst: %s", st)
				}
				if st := m.CopyFileRange(ctx, src, 0, dst, 0, 4*size, 0, &count, nil); st != 0 || count != 4*size {
					t.Fatalf("copy file range: %d bytes, %s", count, st)
				}
			}
			select {
			case <-compacted:
			case <-time.After(time.Minute):
				t.Fatal("the source was not compacted")
			}
			if interleaved == blocked {
				t.Fatalf("compaction committed during the clone: got %t, want %t", interleaved, !blocked)
			}
			if ss, st := m.getBase().en.doRead(ctx, src, 0); st != 0 || len(ss) != 1 {
				t.Fatalf("source should have 1 slice after compaction: got %d, %s", len(ss), st)
			}

			if st := m.Lookup(ctx, dstDir, "f", &dst, &Attr{}, false); st != 0 {
				t.Fatalf("lookup clone: %s", st)
			}
			ss, st := m.getBase().en.doRead(ctx, dst, 0)
			if st != 0 || len(ss) == 0 {
				t.Fatalf("read clone: got %d slices, %s", len(ss), st)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, s := range ss {
				if deleted[s.id] {
					t.Errorf("clone uses slice %d, which the compaction deleted", s.id)
				}
			}
		})
	}
}

func testCleanupDetachedNodes(t *testing.T, m Meta) {
	ctx := Background()
	var srcDir, srcSub, srcFile Ino
	if eno := m.Mkdir(ctx, RootInode, "detachedSrc", 0777, 022, 0, &srcDir, nil); eno != 0 {
		t.Fatalf("mkdir detachedSrc: %s", eno)
	}
	if eno := m.Mkdir(ctx, srcDir, "sub", 0777, 022, 0, &srcSub, nil); eno != 0 {
		t.Fatalf("mkdir sub: %s", eno)
	}
	if eno := m.Mknod(ctx, srcSub, "immutable", TypeFile, 0777, 022, 0, "", &srcFile, nil); eno != 0 {
		t.Fatalf("mknod immutable: %s", eno)
	}
	if eno := m.SetAttr(ctx, srcFile, SetAttrFlag, 0, &Attr{Flags: FlagImmutable}); eno != 0 {
		t.Fatalf("setattr immutable: %s", eno)
	}
	if eno := m.SetAttr(ctx, srcSub, SetAttrFlag, 0, &Attr{Flags: FlagAppend}); eno != 0 {
		t.Fatalf("setattr sub: %s", eno)
	}

	// an interrupted clone leaves a detached tree behind: the entries are copied,
	// but the top directory is never attached to its parent
	var dstIno Ino
	var count uint64
	if eno := m.getBase().cloneEntry(ctx, srcDir, RootInode, "detachedDst", &dstIno, CLONE_MODE_PRESERVE_ATTR, 022, &count, true, make(chan struct{}, 4)); eno != 0 {
		t.Fatalf("clone entry: %s", eno)
	}
	var dstSub, dstFile Ino
	var dstAttr Attr
	if eno := m.Lookup(ctx, dstIno, "sub", &dstSub, &dstAttr, false); eno != 0 {
		t.Fatalf("lookup sub: %s", eno)
	}
	if eno := m.Lookup(ctx, dstSub, "immutable", &dstFile, &dstAttr, false); eno != 0 {
		t.Fatalf("lookup immutable: %s", eno)
	}
	if dstAttr.Flags&FlagImmutable == 0 {
		t.Fatalf("clone should copy attr flags, or the detached tree is reapable anyway")
	}

	edge := time.Now().Add(time.Minute)
	detached := func() bool {
		for _, ino := range m.(engine).doFindDetachedNodes(edge) {
			if ino == dstIno {
				return true
			}
		}
		return false
	}
	if !detached() {
		t.Fatalf("detached node %d not found", dstIno)
	}
	m.CleanupDetachedNodesBefore(ctx, edge, nil)
	if detached() {
		t.Fatalf("detached tree %d should be cleaned up", dstIno)
	}
	for _, ino := range []Ino{dstIno, dstSub, dstFile} {
		if eno := m.GetAttr(ctx, ino, &dstAttr); eno != syscall.ENOENT {
			t.Fatalf("inode %d of the detached tree should be removed: %s", ino, eno)
		}
	}

	// removing a reachable immutable file is still not allowed
	if eno := m.Remove(ctx, RootInode, "detachedSrc", false, RmrDefaultThreads, nil); eno != syscall.EPERM {
		t.Fatalf("remove immutable file: %s", eno)
	}
	if eno := m.SetAttr(ctx, srcFile, SetAttrFlag, 0, &Attr{}); eno != 0 {
		t.Fatalf("setattr immutable: %s", eno)
	}
	if eno := m.SetAttr(ctx, srcSub, SetAttrFlag, 0, &Attr{}); eno != 0 {
		t.Fatalf("setattr sub: %s", eno)
	}
	if eno := m.Remove(ctx, RootInode, "detachedSrc", false, RmrDefaultThreads, nil); eno != 0 {
		t.Fatalf("remove detachedSrc: %s", eno)
	}
}

func checkEntryTree(t *testing.T, m Meta, srcIno, dstIno Ino, walkFunc func(srcEntry, dstEntry *Entry, dstIno Ino)) {
	var entries1 []*Entry
	if eno := m.Readdir(Background(), srcIno, 1, &entries1); eno != 0 {
		t.Fatalf("Readdir: %s", eno)
	}

	var entries2 []*Entry
	if eno := m.Readdir(Background(), dstIno, 1, &entries2); eno != 0 {
		t.Fatalf("Readdir: %s", eno)
	}
	sort.Slice(entries1, func(i, j int) bool { return string(entries1[i].Name) < string(entries1[j].Name) })
	sort.Slice(entries2, func(i, j int) bool { return string(entries2[i].Name) < string(entries2[j].Name) })
	if len(entries1) != len(entries2) {
		t.Fatalf("number of children: %d != %d", len(entries1), len(entries2))
	}
	for idx, entry := range entries1 {
		if string(entry.Name) == "." || string(entry.Name) == ".." {
			continue
		}
		if entry.Attr.Typ == TypeDirectory {
			checkEntryTree(t, m, entry.Inode, entries2[idx].Inode, walkFunc)
		}
		walkFunc(entry, entries2[idx], dstIno)
	}
}

func checkEntry(t *testing.T, m Meta, srcEntry, dstEntry *Entry, dstParentIno Ino) {
	if !bytes.Equal(srcEntry.Name, dstEntry.Name) {
		t.Fatalf("unmatched name: %s, %s", srcEntry.Name, dstEntry.Name)
	}
	srcAttr := srcEntry.Attr
	dstAttr := dstEntry.Attr
	if dstAttr.Parent != dstParentIno {
		t.Fatalf("unmatched parent: %d, %d", dstAttr.Parent, dstParentIno)
	}
	if srcAttr.Typ == TypeFile && dstAttr.Nlink != 1 || srcAttr.Typ != TypeFile && srcAttr.Nlink != dstAttr.Nlink {
		t.Fatalf("nlink not correct: srcType:%d,srcNlink:%d,dstType:%d,dstNlink:%d", srcAttr.Typ, srcAttr.Nlink, dstAttr.Typ, dstAttr.Nlink)
	}

	srcAttr.Nlink = 0
	dstAttr.Nlink = 0
	srcAttr.Parent = 0
	dstAttr.Parent = 0
	srcAttr.Atime = 0
	srcAttr.Atimensec = 0
	dstAttr.Atime = 0
	dstAttr.Atimensec = 0
	if *srcAttr != *dstAttr {
		t.Fatalf("unmatched attr: %#v, %#v", *srcAttr, *dstAttr)
	}

	// check xattr
	var value1 []byte
	if eno := m.ListXattr(Background(), srcEntry.Inode, &value1); eno != 0 {
		t.Fatalf("list xattr: %s", eno)
	}
	keys := bytes.Split(value1, []byte{0})
	for _, key := range keys {
		if len(key) == 0 {
			continue
		}
		var v1, v2 []byte
		if eno := m.GetXattr(Background(), srcEntry.Inode, string(key), &v1); eno != 0 {
			t.Fatalf("get xattr: %s", eno)
		}
		if eno := m.GetXattr(Background(), dstEntry.Inode, string(key), &v2); eno != 0 {
			t.Fatalf("get xattr: %s", eno)
		}
		if !bytes.Equal(v1, v2) {
			t.Fatalf("xattr not equal")
		}
	}
}
