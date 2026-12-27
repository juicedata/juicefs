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
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	// A stale delta can drive the stored usage negative. Reading it must
	// return the actual directory contents, even if the engine repairs on write.
	require.NoError(t, m.getBase().en.doUpdateDirStat(Background(), map[Ino]dirStat{
		testInode: {space: -3 * align4K(0), inodes: -2},
	}))
	stat, st := m.GetDirStat(Background(), testInode)
	require.Zero(t, st)
	require.Equal(t, &dirStat{4097, align4K(4097), 1}, stat)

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

	// Hard links to a symlink count as entries, but not as regular-file bytes.
	ctx := Background()
	var symlink Ino
	require.Zero(t, m.Symlink(ctx, testInode, "symlink", "target", &symlink, nil))
	require.Zero(t, m.Link(ctx, symlink, testInode, "alias", nil))
	getStat := func() (*dirStat, syscall.Errno) { return m.GetDirStat(ctx, testInode) }
	require.NoError(t, waitCheckResult(m, dirStat{0, 2 * align4K(0), 2}, getStat))
	require.Zero(t, m.Unlink(ctx, testInode, "alias"))
	require.Zero(t, m.Unlink(ctx, testInode, "symlink"))
	require.NoError(t, waitCheckResult(m, dirStat{}, getStat))
}

func testRenameDirStat(t *testing.T, m Meta, trash bool) {
	ctx := Background()
	if trash {
		format := testFormat()
		format.TrashDays = 1
		require.NoError(t, m.Init(format, false))
		defer func() { require.NoError(t, m.Init(testFormat(), false)) }()
	}
	require.NoError(t, m.NewSession(true))
	defer m.CloseSession()

	var dir1, dir2 Ino
	require.Zero(t, m.Mkdir(ctx, RootInode, "rename-src", 0755, 022, 0, &dir1, nil))
	require.Zero(t, m.Mkdir(ctx, RootInode, "rename-dst", 0755, 022, 0, &dir2, nil))
	defer m.Rmdir(ctx, RootInode, "rename-src")
	defer m.Rmdir(ctx, RootInode, "rename-dst")

	create := func(t *testing.T, dir Ino, name string) Ino {
		t.Helper()
		var ino Ino
		require.Zero(t, m.Create(ctx, dir, name, 0644, 022, 0, &ino, nil))
		t.Cleanup(func() { assert.Zero(t, m.Close(ctx, ino)) })
		return ino
	}
	checkEntry := func(t *testing.T, dir Ino, name string, want Ino) {
		t.Helper()
		var got Ino
		require.Zero(t, m.Lookup(ctx, dir, name, &got, &Attr{}, false))
		require.Equal(t, want, got)
	}
	checkTrash := func(t *testing.T, dir, ino Ino, name string) (Ino, string) {
		t.Helper()
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, ino, &attr))
		require.True(t, attr.Parent.IsTrash(), "inode %d has parent %d", ino, attr.Parent)
		entry := m.getBase().trashEntry(dir, ino, name)
		checkEntry(t, attr.Parent, entry, ino)
		return attr.Parent, entry
	}

	for _, tc := range []struct {
		name      string
		dst       Ino
		overwrite bool
		flags     uint32
	}{
		{"SameDir", dir1, false, 0},
		{"CrossDir", dir2, false, 0},
		{"SameDirOverwrite", dir1, true, 0},
		{"CrossDirOverwrite", dir2, true, 0},
		{"SameDirExchange", dir1, true, RenameExchange},
		{"CrossDirExchange", dir2, true, RenameExchange},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertInodes(t, m, "initial source", dir1, 0)
			assertInodes(t, m, "initial destination", dir2, 0)
			src := create(t, dir1, "from")
			assertInodes(t, m, "after create source", dir1, 1)
			var dst Ino
			if tc.overwrite {
				dst = create(t, tc.dst, "to")
				if tc.dst == dir1 {
					assertInodes(t, m, "before rename", dir1, 2)
				} else {
					assertInodes(t, m, "before rename destination", dir2, 1)
				}
			}
			require.Zero(t, m.Rename(ctx, dir1, "from", tc.dst, "to", tc.flags, nil, nil))
			checkEntry(t, tc.dst, "to", src)
			if tc.flags == RenameExchange {
				checkEntry(t, dir1, "from", dst)
				if tc.dst == dir1 {
					assertInodes(t, m, "after exchange", dir1, 2)
				} else {
					assertInodes(t, m, "after exchange source", dir1, 1)
					assertInodes(t, m, "after exchange destination", dir2, 1)
				}
				require.Zero(t, m.Unlink(ctx, dir1, "from"))
			} else {
				assertInodes(t, m, "after rename destination", tc.dst, 1)
				if tc.dst != dir1 {
					assertInodes(t, m, "after rename source", dir1, 0)
				}
				if trash && tc.overwrite {
					checkTrash(t, tc.dst, dst, "to")
				}
			}
			require.Zero(t, m.Unlink(ctx, tc.dst, "to"))
			assertInodes(t, m, "cleanup source", dir1, 0)
			assertInodes(t, m, "cleanup destination", dir2, 0)
		})
	}

	if trash {
		t.Run("RestoreWithOverwrite", func(t *testing.T) {
			// Keep the source out of the open-file cache so GetAttr reads
			// its new parent immediately after Unlink.
			var src Ino
			require.Zero(t, m.Mknod(ctx, dir1, "from", TypeFile, 0644, 022, 0, "", &src, nil))
			dst := create(t, dir2, "victim")
			require.Zero(t, m.Unlink(ctx, dir1, "from"))
			trashDir, name := checkTrash(t, dir1, src, "from")
			assertInodes(t, m, "before restore source", dir1, 0)
			assertInodes(t, m, "before restore destination", dir2, 1)

			require.Equal(t, syscall.ENOENT, m.Rename(ctx, dir1, "from", dir2, "victim", 0, nil, nil))
			checkEntry(t, dir2, "victim", dst)
			require.Zero(t, m.Rename(ctx, trashDir, name, dir2, "victim", 0, nil, nil))
			checkEntry(t, dir2, "victim", src)
			checkTrash(t, dir2, dst, "victim")
			require.Equal(t, syscall.ENOENT, m.Lookup(ctx, trashDir, name, new(Ino), &Attr{}, false))
			assertInodes(t, m, "after restore source", dir1, 0)
			assertInodes(t, m, "after restore destination", dir2, 1)
			require.Zero(t, m.Unlink(ctx, dir2, "victim"))
			assertInodes(t, m, "cleanup destination", dir2, 0)
		})
		return
	}

	t.Run("SameInode", func(t *testing.T) {
		// Renaming between hard links of the same file is a no-op.
		src := create(t, dir1, "link1")
		require.Zero(t, m.Link(ctx, src, dir2, "link2", nil))
		assertInodes(t, m, "after link source", dir1, 1)
		assertInodes(t, m, "after link destination", dir2, 1)
		for _, flags := range []uint32{0, RenameExchange} {
			var ino Ino
			var attr Attr
			require.Zero(t, m.Rename(ctx, dir1, "link1", dir2, "link2", flags, &ino, &attr))
			require.Equal(t, src, ino)
			require.Equal(t, uint8(TypeFile), attr.Typ)
			require.Equal(t, uint32(2), attr.Nlink)
			checkEntry(t, dir1, "link1", src)
			checkEntry(t, dir2, "link2", src)
			assertInodes(t, m, "source after rename", dir1, 1)
			assertInodes(t, m, "destination after rename", dir2, 1)
		}
		require.Zero(t, m.Unlink(ctx, dir1, "link1"))
		require.Zero(t, m.Unlink(ctx, dir2, "link2"))
		assertInodes(t, m, "cleanup source", dir1, 0)
		assertInodes(t, m, "cleanup destination", dir2, 0)
	})
}
