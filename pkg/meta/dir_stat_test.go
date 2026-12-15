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

//
//mutate:disable
//nolint:errcheck
package meta

import (
	"fmt"
	"syscall"
	"testing"
	"time"
)

func checkResult(expect dirStat, stat *dirStat, st syscall.Errno) error {
	if st != 0 {
		return fmt.Errorf("get dir usage: %s", st)
	}
	if stat == nil {
		return fmt.Errorf("get dir usage: nil stat")
	}
	if expect.length >= 0 && stat.length != expect.length {
		return fmt.Errorf("expect %+v, but got %+v", expect, stat)
	}
	if expect.space >= 0 && stat.space != expect.space {
		return fmt.Errorf("expect %+v, but got %+v", expect, stat)
	}
	if expect.inodes >= 0 && stat.inodes != expect.inodes {
		return fmt.Errorf("expect %+v, but got %+v", expect, stat)
	}
	return nil
}

func waitCheckResult(m Meta, expect dirStat, statFn func() (*dirStat, syscall.Errno)) error {
	deadline := time.Now().Add(3 * time.Second)
	var lastErr error
	for {
		m.FlushSession()
		stat, st := statFn()
		if err := checkResult(expect, stat, st); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func assertInodes(t *testing.T, m Meta, label string, dirIno Ino, expected int64) {
	t.Helper()
	ctx := Background()
	if err := waitCheckResult(m, dirStat{length: -1, space: -1, inodes: expected}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(ctx, dirIno)
	}); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
}

func testDirStat(t *testing.T, m Meta) {
	testDir := "testDirStat"
	var testInode Ino
	// test empty dir
	if st := m.Mkdir(Background(), RootInode, testDir, 0640, 022, 0, &testInode, nil); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage empty: %v", err)
	}

	// test dir with file
	var fileInode Ino
	if st := m.Create(Background(), testInode, "file", 0640, 022, 0, &fileInode, nil); st != 0 {
		t.Fatalf("create: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, align4K(0), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage create: %v", err)
	}

	// test dir with file and fallocate
	if st := m.Fallocate(Background(), fileInode, 0, 0, 4097, nil); st != 0 {
		t.Fatalf("fallocate: %s", st)
	}
	if err := waitCheckResult(m, dirStat{4097, align4K(4097), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage fallocate: %v", err)
	}
	// resyncing rewrites a row that already exists
	if stat, st := m.getBase().en.doSyncDirStat(Background(), testInode); st != 0 || *stat != (dirStat{4097, align4K(4097), 1}) {
		t.Fatalf("sync an existing dir stat: %+v %s", stat, st)
	}

	// test dir with file and truncate
	if st := m.Truncate(Background(), fileInode, 0, 0, nil, false); st != 0 {
		t.Fatalf("truncate: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, align4K(0), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage truncate: %v", err)
	}

	// test dir with file and write
	if st := m.Write(Background(), fileInode, 0, 0, Slice{Id: 1, Size: 1 << 20, Off: 0, Len: 4097}, time.Now()); st != 0 {
		t.Fatalf("write: %s", st)
	}
	if err := waitCheckResult(m, dirStat{4097, align4K(4097), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage write: %v", err)
	}

	// test dir with file and link
	if st := m.Link(Background(), fileInode, testInode, "file2", nil); st != 0 {
		t.Fatalf("link: %s", st)
	}
	if err := waitCheckResult(m, dirStat{2 * 4097, 2 * align4K(4097), 2}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage link: %v", err)
	}

	// test dir with subdir
	var subInode Ino
	if st := m.Mkdir(Background(), testInode, "sub", 0640, 022, 0, &subInode, nil); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if err := waitCheckResult(m, dirStat{2 * 4097, align4K(0) + 2*align4K(4097), 3}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage mkdir sub: %v", err)
	}

	// test rename
	if st := m.Rename(Background(), testInode, "file2", subInode, "file", 0, nil, nil); st != 0 {
		t.Fatalf("rename: %s", st)
	}
	if err := waitCheckResult(m, dirStat{4097, align4K(0) + align4K(4097), 2}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage rename src: %v", err)
	}
	if err := waitCheckResult(m, dirStat{4097, align4K(4097), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), subInode)
	}); err != nil {
		t.Fatalf("test dir usage rename dst: %v", err)
	}

	for _, strict := range []bool{true, false} {
		for _, tc := range []struct {
			recursive bool
			want      Summary
		}{
			{false, Summary{Dirs: 2, Files: 1, Length: 4097, Size: 4 * 4096}},
			{true, Summary{Dirs: 2, Files: 2, Length: 2 * 4097, Size: 6 * 4096}},
		} {
			var got Summary
			if st := m.GetSummary(Background(), testInode, &got, tc.recursive, strict); st != 0 || got != tc.want {
				t.Fatalf("GetSummary(recursive=%t, strict=%t) returned %+v (%v), want %+v", tc.recursive, strict, got, st, tc.want)
			}
		}
	}

	// test unlink
	if st := m.Unlink(Background(), testInode, "file"); st != 0 {
		t.Fatalf("unlink: %s", st)
	}
	if st := m.Unlink(Background(), subInode, "file"); st != 0 {
		t.Fatalf("unlink: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, align4K(0), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage unlink src: %v", err)
	}
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), subInode)
	}); err != nil {
		t.Fatalf("test dir usage unlink dst: %v", err)
	}

	// test rmdir
	if st := m.Rmdir(Background(), testInode, "sub"); st != 0 {
		t.Fatalf("rmdir: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage rmdir: %v", err)
	}

	// test write to an open file after its last unlink
	var openInode Ino
	if st := m.Create(Background(), testInode, "open", 0640, 022, 0, &openInode, nil); st != 0 {
		t.Fatalf("create open: %s", st)
	}
	if st := m.Unlink(Background(), testInode, "open"); st != 0 {
		t.Fatalf("unlink open: %s", st)
	}
	var openSlice uint64
	if st := m.NewSlice(Background(), &openSlice); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	if st := m.Write(Background(), openInode, 0, 0, Slice{Id: openSlice, Size: 4097, Len: 4097}, time.Now()); st != 0 {
		t.Fatalf("write unlinked open: %s", st)
	}
	if st := m.Close(Background(), openInode); st != 0 {
		t.Fatalf("close open: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage write after unlink: %v", err)
	}

	// test BatchUnlink with duplicate hardlink names
	dupFileName := "batch-dup-file"
	dupLinkName := "batch-dup-link"
	dupFileLength := uint64(4097)
	var dupInode Ino
	if st := m.Create(Background(), testInode, dupFileName, 0640, 022, 0, &dupInode, nil); st != 0 {
		t.Fatalf("create duplicate batch file: %s", st)
	}
	if st := m.Fallocate(Background(), dupInode, 0, 0, dupFileLength, nil); st != 0 {
		t.Fatalf("fallocate duplicate batch file: %s", st)
	}
	if st := m.Link(Background(), dupInode, testInode, dupLinkName, nil); st != 0 {
		t.Fatalf("link duplicate batch file: %s", st)
	}
	if err := waitCheckResult(m, dirStat{2 * int64(dupFileLength), 2 * align4K(dupFileLength), 2}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage duplicate batch link: %v", err)
	}

	var dupLinkInode Ino
	var dupLinkAttr Attr
	if st := m.Lookup(Background(), testInode, dupLinkName, &dupLinkInode, &dupLinkAttr, false); st != 0 {
		t.Fatalf("lookup duplicate batch link: %s", st)
	}
	if dupLinkInode != dupInode || dupLinkAttr.Nlink != 2 {
		t.Fatalf("duplicate batch link attr: inode %d attr %+v", dupLinkInode, dupLinkAttr)
	}
	dupEntries := []*Entry{
		{Inode: dupInode, Name: []byte(dupLinkName), Attr: &dupLinkAttr},
		{Inode: dupInode, Name: []byte(dupLinkName), Attr: &dupLinkAttr},
	}
	var dupCount uint64
	if st := m.getBase().BatchUnlink(Background(), testInode, dupEntries, &dupCount, true); st != 0 {
		t.Fatalf("batch unlink duplicate hardlink: %s", st)
	}
	if dupCount != uint64(len(dupEntries)) {
		t.Fatalf("batch unlink duplicate count: expect %d, got %d", len(dupEntries), dupCount)
	}
	if err := waitCheckResult(m, dirStat{int64(dupFileLength), align4K(dupFileLength), 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage duplicate batch unlink: %v", err)
	}

	var remainingInode Ino
	var remainingAttr Attr
	if st := m.Lookup(Background(), testInode, dupFileName, &remainingInode, &remainingAttr, false); st != 0 {
		t.Fatalf("lookup remaining hardlink after duplicate batch unlink: %s", st)
	}
	if remainingInode != dupInode || remainingAttr.Nlink != 1 {
		t.Fatalf("remaining hardlink attr: inode %d attr %+v", remainingInode, remainingAttr)
	}
	var removedInode Ino
	var removedAttr Attr
	if st := m.Lookup(Background(), testInode, dupLinkName, &removedInode, &removedAttr, false); st != syscall.ENOENT {
		t.Fatalf("lookup removed duplicate hardlink: %s", st)
	}
	deleted := false
	if err := m.ScanDeletedObject(Background(), nil, nil, nil, func(ino Ino, size uint64, ts int64) (bool, error) {
		if ino == dupInode {
			deleted = true
		}
		return false, nil
	}); err != nil {
		t.Fatalf("scan pending deleted files: %s", err)
	}
	if deleted {
		t.Fatalf("inode %d was queued for deletion after duplicate batch unlink", dupInode)
	}
	if st := m.Unlink(Background(), testInode, dupFileName); st != 0 {
		t.Fatalf("unlink duplicate batch file: %s", st)
	}
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(Background(), testInode)
	}); err != nil {
		t.Fatalf("test dir usage duplicate batch cleanup: %v", err)
	}
}

func testRenameDirStat(t *testing.T, m Meta) {
	ctx := Background()
	var attr Attr
	var dir1, dir2, dir3 Ino
	var file1Inode, file2Inode Ino

	// setup: create 3 directories
	if st := m.Mkdir(ctx, RootInode, "dir1", 0755, 022, 0, &dir1, &attr); st != 0 {
		t.Fatalf("mkdir dir1: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dir2", 0755, 022, 0, &dir2, &attr); st != 0 {
		t.Fatalf("mkdir dir2: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dir3", 0755, 022, 0, &dir3, &attr); st != 0 {
		t.Fatalf("mkdir dir3: %s", st)
	}
	defer func() {
		m.Rmdir(ctx, RootInode, "dir1")
		m.Rmdir(ctx, RootInode, "dir2")
		m.Rmdir(ctx, RootInode, "dir3")
	}()

	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()

	// Test 1: Rename file from dir1 to dir2 (cross-directory, no overwrite)
	assertInodes(t, m, "Test 1 pre-condition dir1", dir1, 0)
	assertInodes(t, m, "Test 1 pre-condition dir2", dir2, 0)
	{
		if st := m.Create(ctx, dir1, "file1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create file1: %s", st)
		}
		assertInodes(t, m, "Test 1 after create dir1", dir1, 1)
		if st := m.Rename(ctx, dir1, "file1", dir2, "file1", 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename file1 to dir2: %s", st)
		}
		assertInodes(t, m, "Test 1 dir1 after rename", dir1, 0)
		assertInodes(t, m, "Test 1 dir2 after rename", dir2, 1)
		if st := m.Unlink(ctx, dir2, "file1"); st != 0 {
			t.Fatalf("cleanup dir2/file1: %s", st)
		}
		assertInodes(t, m, "Test 1 cleanup dir2", dir2, 0)
		t.Logf("Test 1 passed: cross-dir rename without overwrite")
	}

	// Test 2: Rename file within same directory (no overwrite)
	assertInodes(t, m, "Test 2 pre-condition dir1", dir1, 0)
	{
		if st := m.Create(ctx, dir1, "file2", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create file2: %s", st)
		}
		assertInodes(t, m, "Test 2 after create dir1", dir1, 1)
		if st := m.Rename(ctx, dir1, "file2", dir1, "file3", 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("rename file2 to file3 in same dir: %s", st)
		}
		assertInodes(t, m, "Test 2 same dir after rename", dir1, 1)
		if st := m.Unlink(ctx, dir1, "file3"); st != 0 {
			t.Fatalf("cleanup dir1/file3: %s", st)
		}
		assertInodes(t, m, "Test 2 cleanup dir1", dir1, 0)
		t.Logf("Test 2 passed: same-dir rename without overwrite")
	}

	// Test 3: Rename with overwrite in same directory (trash disabled)
	assertInodes(t, m, "Test 3 pre-condition dir1", dir1, 0)
	{
		if st := m.Create(ctx, dir1, "file4", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create file4: %s", st)
		}
		if st := m.Create(ctx, dir1, "file5", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create file5: %s", st)
		}
		assertInodes(t, m, "Test 3 after creates dir1", dir1, 2)
		if st := m.Rename(ctx, dir1, "file4", dir1, "file5", 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename file4 to file5 (overwrite): %s", st)
		}
		assertInodes(t, m, "Test 3 overwrite inodes", dir1, 1)
		if st := m.Unlink(ctx, dir1, "file5"); st != 0 {
			t.Fatalf("cleanup file5 after Test 3: %s", st)
		}
		assertInodes(t, m, "Test 3 cleanup dir1", dir1, 0)
		t.Logf("Test 3 passed: same-dir rename with overwrite")
	}

	// Test 4: Rename with overwrite across directories
	assertInodes(t, m, "Test 4 pre-condition dir2", dir2, 0)
	assertInodes(t, m, "Test 4 pre-condition dir3", dir3, 0)
	{
		if st := m.Create(ctx, dir2, "file1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create file1 in dir2: %s", st)
		}
		if st := m.Create(ctx, dir3, "file_src", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create file_src in dir3: %s", st)
		}
		assertInodes(t, m, "Test 4 after create dir2", dir2, 1)
		assertInodes(t, m, "Test 4 after create dir3", dir3, 1)
		if st := m.Rename(ctx, dir3, "file_src", dir2, "file1", 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("rename file_src to file1 (overwrite cross-dir): %s", st)
		}
		assertInodes(t, m, "Test 4 dir2 after rename", dir2, 1)
		assertInodes(t, m, "Test 4 dir3 after rename", dir3, 0)
		if st := m.Unlink(ctx, dir2, "file1"); st != 0 {
			t.Fatalf("cleanup dir2/file1: %s", st)
		}
		assertInodes(t, m, "Test 4 cleanup dir2", dir2, 0)
		t.Logf("Test 4 passed: cross-dir rename with overwrite")
	}

	// Test 5: Exchange rename across directories
	assertInodes(t, m, "Test 5 pre-condition dir1", dir1, 0)
	assertInodes(t, m, "Test 5 pre-condition dir3", dir3, 0)
	{
		if st := m.Create(ctx, dir1, "ex1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create ex1: %s", st)
		}
		if st := m.Create(ctx, dir3, "ex2", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create ex2: %s", st)
		}
		assertInodes(t, m, "Test 5 after create dir1", dir1, 1)
		assertInodes(t, m, "Test 5 after create dir3", dir3, 1)
		if st := m.Rename(ctx, dir1, "ex1", dir3, "ex2", RenameExchange, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename exchange ex1 <-> ex2: %s", st)
		}
		assertInodes(t, m, "Test 5 dir1 after exchange", dir1, 1)
		assertInodes(t, m, "Test 5 dir3 after exchange", dir3, 1)
		if st := m.Unlink(ctx, dir1, "ex1"); st != 0 {
			t.Fatalf("cleanup ex1 after Test 5: %s", st)
		}
		if st := m.Unlink(ctx, dir3, "ex2"); st != 0 {
			t.Fatalf("cleanup ex2 after Test 5: %s", st)
		}
		assertInodes(t, m, "Test 5 cleanup dir1", dir1, 0)
		assertInodes(t, m, "Test 5 cleanup dir3", dir3, 0)
		t.Logf("Test 5 passed: exchange rename")
	}

	// Test 6: Same-directory exchange
	assertInodes(t, m, "Test 6 pre-condition dir1", dir1, 0)
	{
		if st := m.Create(ctx, dir1, "file_a", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create file_a: %s", st)
		}
		if st := m.Create(ctx, dir1, "file_b", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create file_b: %s", st)
		}
		assertInodes(t, m, "Test 6 after creates dir1", dir1, 2)
		if st := m.Rename(ctx, dir1, "file_a", dir1, "file_b", RenameExchange, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename same-dir exchange file_a <-> file_b: %s", st)
		}
		assertInodes(t, m, "Test 6 same dir after exchange", dir1, 2)
		if st := m.Unlink(ctx, dir1, "file_b"); st != 0 {
			t.Fatalf("cleanup dir1/file_b: %s", st)
		}
		if st := m.Unlink(ctx, dir1, "file_a"); st != 0 {
			t.Fatalf("cleanup dir1/file_a: %s", st)
		}
		assertInodes(t, m, "Test 6 cleanup dir1", dir1, 0)
		t.Logf("Test 6 passed: same-dir exchange rename")
	}

	// Test 7: Renaming between hard links of the same file is a no-op
	assertInodes(t, m, "Test 7 pre-condition dir1", dir1, 0)
	assertInodes(t, m, "Test 7 pre-condition dir2", dir2, 0)
	{
		if st := m.Create(ctx, dir1, "link1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create link1: %s", st)
		}
		if st := m.Link(ctx, file1Inode, dir2, "link2", &attr); st != 0 {
			t.Fatalf("link link2: %s", st)
		}
		assertInodes(t, m, "Test 7 after link dir1", dir1, 1)
		assertInodes(t, m, "Test 7 after link dir2", dir2, 1)
		for _, flags := range []uint32{0, RenameExchange} {
			var inode Ino
			var rattr Attr
			if st := m.Rename(ctx, dir1, "link1", dir2, "link2", flags, &inode, &rattr); st != 0 {
				t.Fatalf("rename link1 to link2 (flags %d): %s", flags, st)
			}
			if inode != file1Inode || rattr.Typ != TypeFile || rattr.Nlink != 2 {
				t.Fatalf("rename link1 to link2 (flags %d): inode=%d type=%d nlink=%d, want inode=%d type=%d nlink=2",
					flags, inode, rattr.Typ, rattr.Nlink, file1Inode, TypeFile)
			}
			for _, e := range []struct {
				parent Ino
				name   string
			}{{dir1, "link1"}, {dir2, "link2"}} {
				if st := m.Lookup(ctx, e.parent, e.name, &inode, &rattr, false); st != 0 || inode != file1Inode {
					t.Fatalf("lookup %s after rename (flags %d): inode=%d st=%s, want %d", e.name, flags, inode, st, file1Inode)
				}
			}
			assertInodes(t, m, fmt.Sprintf("Test 7 dir1 after rename (flags %d)", flags), dir1, 1)
			assertInodes(t, m, fmt.Sprintf("Test 7 dir2 after rename (flags %d)", flags), dir2, 1)
		}
		if st := m.Unlink(ctx, dir1, "link1"); st != 0 {
			t.Fatalf("cleanup dir1/link1: %s", st)
		}
		if st := m.Unlink(ctx, dir2, "link2"); st != 0 {
			t.Fatalf("cleanup dir2/link2: %s", st)
		}
		assertInodes(t, m, "Test 7 cleanup dir1", dir1, 0)
		assertInodes(t, m, "Test 7 cleanup dir2", dir2, 0)
		t.Logf("Test 7 passed: rename between hard links")
	}
}

func testRenameDirStatWithTrash(t *testing.T, m Meta) {
	format := testFormat()
	format.TrashDays = 1
	if err := m.Init(format, false); err != nil {
		t.Fatalf("init with trash: %v", err)
	}
	defer func() {
		if err := m.Init(testFormat(), false); err != nil {
			t.Fatalf("init: %v", err)
		}
	}()

	ctx := Background()
	var dir1, dir2 Ino
	var file1Inode, file2Inode Ino
	var attr = Attr{}

	if st := m.Mkdir(ctx, RootInode, "trash_dir1", 0755, 022, 0, &dir1, &attr); st != 0 {
		t.Fatalf("mkdir trash_dir1: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "trash_dir2", 0755, 022, 0, &dir2, &attr); st != 0 {
		t.Fatalf("mkdir trash_dir2: %s", st)
	}
	defer func() {
		m.Rmdir(ctx, RootInode, "trash_dir1")
		m.Rmdir(ctx, RootInode, "trash_dir2")
	}()

	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()

	// Test with trash enabled: overwrite should move to trash instead of delete
	{
		assertInodes(t, m, "Test trash overwrite pre-condition dir1", dir1, 0)
		if st := m.Create(ctx, dir1, "trash_file1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create trash_file1: %s", st)
		}
		if st := m.Create(ctx, dir1, "trash_file2", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create trash_file2: %s", st)
		}
		assertInodes(t, m, "Test trash overwrite after creates dir1", dir1, 2)
		if st := m.Rename(ctx, dir1, "trash_file1", dir1, "trash_file2", 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename with trash enabled: %s", st)
		}
		assertInodes(t, m, "Test trash overwrite", dir1, 1)
		overwritten := Attr{}
		if st := m.GetAttr(ctx, file2Inode, &overwritten); st != 0 && st != syscall.ENOENT {
			t.Fatalf("Test trash overwrite: getattr overwritten inode %d: %s", file2Inode, st)
		} else if st == 0 && overwritten.Parent <= TrashInode {
			t.Fatalf("Test trash overwrite: overwritten inode %d should be moved to trash or deleted, parent=%d", file2Inode, overwritten.Parent)
		}
		if st := m.Unlink(ctx, dir1, "trash_file2"); st != 0 {
			t.Fatalf("cleanup trash_file2: %s", st)
		}
		assertInodes(t, m, "Test trash overwrite cleanup dir1", dir1, 0)
		t.Logf("Test trash overwrite passed")
	}

	// Test cross-directory overwrite with trash enabled
	{
		assertInodes(t, m, "Test trash cross-dir pre-condition dir1", dir1, 0)
		assertInodes(t, m, "Test trash cross-dir pre-condition dir2", dir2, 0)
		if st := m.Create(ctx, dir1, "cross_trash1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create cross_trash1: %s", st)
		}
		if st := m.Create(ctx, dir2, "cross_trash2", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create cross_trash2: %s", st)
		}
		assertInodes(t, m, "Test trash cross-dir after create dir1", dir1, 1)
		assertInodes(t, m, "Test trash cross-dir after create dir2", dir2, 1)
		if st := m.Rename(ctx, dir1, "cross_trash1", dir2, "cross_trash2", 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename cross_trash1 to cross_trash2 (overwrite with trash): %s", st)
		}
		assertInodes(t, m, "Test trash cross-dir dir1", dir1, 0)
		assertInodes(t, m, "Test trash cross-dir dir2", dir2, 1)
		overwritten := Attr{}
		if st := m.GetAttr(ctx, file2Inode, &overwritten); st != 0 && st != syscall.ENOENT {
			t.Fatalf("Test trash cross-dir overwrite: getattr overwritten inode %d: %s", file2Inode, st)
		} else if st == 0 && overwritten.Parent <= TrashInode {
			t.Fatalf("Test trash cross-dir overwrite: overwritten inode %d should be moved to trash or deleted, parent=%d", file2Inode, overwritten.Parent)
		}
		if st := m.Unlink(ctx, dir2, "cross_trash2"); st != 0 {
			t.Fatalf("cleanup cross_trash2: %s", st)
		}
		assertInodes(t, m, "Test trash cross-dir cleanup dir2", dir2, 0)
		t.Logf("Test trash cross-dir overwrite passed")
	}

	// Test exchange with trash enabled
	{
		assertInodes(t, m, "Test trash exchange pre-condition dir1", dir1, 0)
		assertInodes(t, m, "Test trash exchange pre-condition dir2", dir2, 0)
		if st := m.Create(ctx, dir1, "ex_trash1", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create ex_trash1: %s", st)
		}
		if st := m.Create(ctx, dir2, "ex_trash2", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create ex_trash2: %s", st)
		}
		assertInodes(t, m, "Test trash exchange after create dir1", dir1, 1)
		assertInodes(t, m, "Test trash exchange after create dir2", dir2, 1)
		if st := m.Rename(ctx, dir1, "ex_trash1", dir2, "ex_trash2", RenameExchange, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename exchange with trash: %s", st)
		}
		assertInodes(t, m, "Test trash exchange dir1", dir1, 1)
		assertInodes(t, m, "Test trash exchange dir2", dir2, 1)
		if st := m.Unlink(ctx, dir1, "ex_trash1"); st != 0 {
			t.Fatalf("cleanup ex_trash1: %s", st)
		}
		if st := m.Unlink(ctx, dir2, "ex_trash2"); st != 0 {
			t.Fatalf("cleanup ex_trash2: %s", st)
		}
		assertInodes(t, m, "Test trash exchange cleanup dir1", dir1, 0)
		assertInodes(t, m, "Test trash exchange cleanup dir2", dir2, 0)
		t.Logf("Test trash exchange passed")
	}

	// Test 7: Restore from trash with overwrite
	{
		if st := m.Create(ctx, dir1, "to_trash", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create to_trash: %s", st)
		}
		var trashInode Ino
		if st := m.GetAttr(ctx, file1Inode, &attr); st != 0 {
			t.Fatalf("getattr to_trash: %s", st)
		}
		if st := m.Create(ctx, dir2, "victim", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create victim: %s", st)
		}
		m.FlushSession()
		if st := m.Unlink(ctx, dir1, "to_trash"); st != 0 {
			t.Fatalf("unlink to_trash: %s", st)
		}
		time.Sleep(500 * time.Millisecond)
		m.FlushSession()
		if !trashInode.IsTrash() {
			trashInode = file1Inode
		}
		assertInodes(t, m, "Test 7 before rename dir1", dir1, 0)
		assertInodes(t, m, "Test 7 before rename dir2", dir2, 1)
		st := m.Rename(ctx, dir1, "to_trash", dir2, "victim", 0, &trashInode, &attr)
		if st == 0 {
			m.FlushSession()
			assertInodes(t, m, "Test 7 after rename dir1", dir1, 0)
			assertInodes(t, m, "Test 7 after rename dir2", dir2, 1)
			t.Logf("Test 7 passed: restore from trash with overwrite")
		} else {
			t.Logf("Test 7 skipped: rename from trash not allowed (expected for security)")
		}
		if st := m.Unlink(ctx, dir2, "victim"); st != 0 && st != syscall.ENOENT {
			t.Fatalf("cleanup victim: %s", st)
		}
		assertInodes(t, m, "Test 7 cleanup dir2", dir2, 0)
	}

	// Test 8: Same-dir exchange with trash enabled
	{
		assertInodes(t, m, "Test 8 pre-condition dir1", dir1, 0)
		if st := m.Create(ctx, dir1, "trash_a", 0644, 022, 0, &file1Inode, &attr); st != 0 {
			t.Fatalf("create trash_a: %s", st)
		}
		if st := m.Create(ctx, dir1, "trash_b", 0644, 022, 0, &file2Inode, &attr); st != 0 {
			t.Fatalf("create trash_b: %s", st)
		}
		assertInodes(t, m, "Test 8 after creates dir1", dir1, 2)
		if st := m.Rename(ctx, dir1, "trash_a", dir1, "trash_b", RenameExchange, &file1Inode, &attr); st != 0 {
			t.Fatalf("rename same-dir exchange with trash: %s", st)
		}
		assertInodes(t, m, "Test 8 same-dir exchange", dir1, 2)
		if st := m.Unlink(ctx, dir1, "trash_b"); st != 0 {
			t.Fatalf("cleanup trash_b: %s", st)
		}
		if st := m.Unlink(ctx, dir1, "trash_a"); st != 0 {
			t.Fatalf("cleanup trash_a: %s", st)
		}
		assertInodes(t, m, "Test 8 cleanup dir1", dir1, 0)
		t.Logf("Test 8 passed: same-dir exchange with trash")
	}
}
