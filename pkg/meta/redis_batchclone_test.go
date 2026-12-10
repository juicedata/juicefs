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

package meta

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newTestRedisMeta(t *testing.T, db int) *redisMeta {
	t.Helper()
	metaClient, err := newRedisMeta("redis", "127.0.0.1:6379/"+strconv.Itoa(db), testConfig())
	if err != nil {
		t.Fatalf("create meta: %v", err)
	}
	m, ok := metaClient.(*redisMeta)
	if !ok {
		t.Fatalf("expected *redisMeta, got %T", metaClient)
	}
	t.Cleanup(func() { m.Shutdown() })
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %v", err)
	}
	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	return m
}

func redisSliceRefCount(t *testing.T, m *redisMeta, id uint64, size uint32) int64 {
	t.Helper()
	v, err := m.rdb.HGet(Background(), m.sliceRefs(), m.sliceKey(id, size)).Int64()
	if err == redis.Nil {
		return 0
	}
	if err != nil {
		t.Fatalf("HGet sliceRef for %d/%d: %v", id, size, err)
	}
	return v
}

func TestRedisBatchCloneSharedChunkRefs(t *testing.T) {
	m := newTestRedisMeta(t, 11)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_shared", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_shared: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_shared", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_shared: %s", st)
	}

	var fileA Ino
	if st := m.Mknod(ctx, srcDir, "file_A", TypeFile, 0644, 022, 0, "", &fileA, nil); st != 0 {
		t.Fatalf("mknod file_A: %s", st)
	}
	var sliceID uint64
	if st := m.NewSlice(ctx, &sliceID); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	const chunkSize = uint32(4096)
	if st := m.Write(ctx, fileA, 0, 0, Slice{Id: sliceID, Size: chunkSize, Off: 0, Len: chunkSize}, time.Now()); st != 0 {
		t.Fatalf("write file_A: %s", st)
	}

	// file_B is a hardlink to file_A, so two entries in the same batch share the exact source chunk.
	if st := m.Link(ctx, fileA, srcDir, "file_B", nil); st != 0 {
		t.Fatalf("link file_B -> file_A: %s", st)
	}

	before := redisSliceRefCount(t, m, sliceID, chunkSize)

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_shared: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		n := string(e.Name)
		if n == "." || n == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != 2 {
		t.Fatalf("expected 2 batch entries, got %d", len(batchEntries))
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone shared chunk entries: %s", st)
	}
	if cloned != 2 {
		t.Fatalf("BatchClone cloned count mismatch: want 2 got %d", cloned)
	}

	after := redisSliceRefCount(t, m, sliceID, chunkSize)
	if after != before+2 {
		t.Fatalf("sliceRef mismatch after batch clone: before=%d after=%d want=%d", before, after, before+2)
	}

	var dstA, dstB Ino
	var dstAAttr, dstBAttr Attr
	if st := m.Lookup(ctx, dstDir, "file_A", &dstA, &dstAAttr, false); st != 0 {
		t.Fatalf("lookup dst file_A: %s", st)
	}
	if st := m.Lookup(ctx, dstDir, "file_B", &dstB, &dstBAttr, false); st != 0 {
		t.Fatalf("lookup dst file_B: %s", st)
	}
	if dstA == dstB {
		t.Fatalf("cloned hardlink entries should become independent files, got same inode %d", dstA)
	}
	if dstAAttr.Typ != TypeFile || dstBAttr.Typ != TypeFile {
		t.Fatalf("cloned entries should be files, got types %d and %d", dstAAttr.Typ, dstBAttr.Typ)
	}
	if dstAAttr.Nlink != 1 || dstBAttr.Nlink != 1 {
		t.Fatalf("cloned files should have nlink=1, got %d and %d", dstAAttr.Nlink, dstBAttr.Nlink)
	}
}

func TestRedisBatchCloneMixedFilesAndSymlinks(t *testing.T) {
	m := newTestRedisMeta(t, 12)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_mix", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_mix: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_mix", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_mix: %s", st)
	}

	for _, name := range []string{"file1", "file2", "file3"} {
		var ino Ino
		if st := m.Mknod(ctx, srcDir, name, TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
	}

	var link1, link2 Ino
	if st := m.Symlink(ctx, srcDir, "link_to_file1", "file1", &link1, nil); st != 0 {
		t.Fatalf("symlink link_to_file1: %s", st)
	}
	if st := m.Symlink(ctx, srcDir, "link_to_file3", "file3", &link2, nil); st != 0 {
		t.Fatalf("symlink link_to_file3: %s", st)
	}

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_mix: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		n := string(e.Name)
		if n == "." || n == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != 5 {
		t.Fatalf("expected 5 entries in batch, got %d", len(batchEntries))
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone mixed files/symlinks: %s", st)
	}
	if cloned != 5 {
		t.Fatalf("BatchClone cloned count mismatch: want 5 got %d", cloned)
	}

	for _, name := range []string{"file1", "file2", "file3"} {
		var ino Ino
		var attr Attr
		if st := m.Lookup(ctx, dstDir, name, &ino, &attr, false); st != 0 {
			t.Fatalf("lookup cloned %s: %s", name, st)
		}
		if attr.Typ != TypeFile {
			t.Fatalf("cloned %s type mismatch: want file got %d", name, attr.Typ)
		}
	}

	checkLink := func(name string, want string) {
		var ino Ino
		var attr Attr
		if st := m.Lookup(ctx, dstDir, name, &ino, &attr, false); st != 0 {
			t.Fatalf("lookup cloned symlink %s: %s", name, st)
		}
		if attr.Typ != TypeSymlink {
			t.Fatalf("cloned %s type mismatch: want symlink got %d", name, attr.Typ)
		}
		var got []byte
		if st := m.ReadLink(ctx, ino, &got); st != 0 {
			t.Fatalf("readlink %s: %s", name, st)
		}
		if string(got) != want {
			t.Fatalf("symlink target mismatch for %s: want %q got %q", name, want, string(got))
		}
	}
	checkLink("link_to_file1", "file1")
	checkLink("link_to_file3", "file3")
}

func TestRedisBatchCloneDuplicateNamesInBatch(t *testing.T) {
	m := newTestRedisMeta(t, 9)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_dup", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_dup: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_dup", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_dup: %s", st)
	}

	var fileA, fileB Ino
	if st := m.Mknod(ctx, srcDir, "file_A", TypeFile, 0644, 022, 0, "", &fileA, nil); st != 0 {
		t.Fatalf("mknod file_A: %s", st)
	}
	if st := m.Mknod(ctx, srcDir, "file_B", TypeFile, 0644, 022, 0, "", &fileB, nil); st != 0 {
		t.Fatalf("mknod file_B: %s", st)
	}

	dupEntries := []*Entry{
		{Inode: fileA, Name: []byte("dup"), Attr: &Attr{Typ: TypeFile}},
		{Inode: fileB, Name: []byte("dup"), Attr: &Attr{Typ: TypeFile}},
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, dupEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone duplicate names: got %s, want success (duplicate skipped)", st)
	}
	if cloned != 1 {
		t.Fatalf("BatchClone duplicate names: want 1 cloned (duplicate skipped), got %d", cloned)
	}

	var dstIno Ino
	var dstAttr Attr
	if st := m.Lookup(ctx, dstDir, "dup", &dstIno, &dstAttr, false); st != 0 {
		t.Fatalf("lookup cloned dup: %s", st)
	}
	if dstAttr.Typ != TypeFile {
		t.Fatalf("cloned dup type mismatch: want file got %d", dstAttr.Typ)
	}
}

func TestRedisBatchCloneSpaceAccounting(t *testing.T) {
	m := newTestRedisMeta(t, 13)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_space", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_space: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_space", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_space: %s", st)
	}

	fileSizes := []uint32{4096, 8192, 12288}
	var expectedSpaceDelta uint64
	var expectedInodeDelta uint64 = uint64(len(fileSizes))
	for i, sz := range fileSizes {
		var ino Ino
		name := "f" + string(rune('1'+i))
		if st := m.Mknod(ctx, srcDir, name, TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
		var sid uint64
		if st := m.NewSlice(ctx, &sid); st != 0 {
			t.Fatalf("new slice for %s: %s", name, st)
		}
		if st := m.Write(ctx, ino, 0, 0, Slice{Id: sid, Size: sz, Off: 0, Len: sz}, time.Now()); st != 0 {
			t.Fatalf("write %s: %s", name, st)
		}
		expectedSpaceDelta += uint64(align4K(uint64(sz)))
	}

	var totalBefore, availBefore, iusedBefore, iavailBefore uint64
	if st := m.StatFS(ctx, RootInode, &totalBefore, &availBefore, &iusedBefore, &iavailBefore); st != 0 {
		t.Fatalf("StatFS before clone: %s", st)
	}
	usedBefore := totalBefore - availBefore

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_space: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		n := string(e.Name)
		if n == "." || n == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != len(fileSizes) {
		t.Fatalf("expected %d batch entries, got %d", len(fileSizes), len(batchEntries))
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone space accounting: %s", st)
	}
	if cloned != uint64(len(fileSizes)) {
		t.Fatalf("BatchClone cloned count mismatch: want %d got %d", len(fileSizes), cloned)
	}

	var totalAfter, availAfter, iusedAfter, iavailAfter uint64
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st := m.StatFS(ctx, RootInode, &totalAfter, &availAfter, &iusedAfter, &iavailAfter); st != 0 {
			t.Fatalf("StatFS after clone: %s", st)
		}
		usedDelta := (totalAfter - availAfter) - usedBefore
		inodeDelta := iusedAfter - iusedBefore
		if usedDelta == expectedSpaceDelta && inodeDelta == expectedInodeDelta {
			t.Logf("space/inode delta verified: usedDelta=%d inodeDelta=%d", usedDelta, inodeDelta)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("space/inode delta mismatch: usedDelta=%d want=%d inodeDelta=%d want=%d",
				usedDelta, expectedSpaceDelta, inodeDelta, expectedInodeDelta)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRedisBatchCloneMultiChunkFile(t *testing.T) {
	m := newTestRedisMeta(t, 14)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_multi_chunk", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_multi_chunk: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_multi_chunk", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_multi_chunk: %s", st)
	}

	var srcFile Ino
	if st := m.Mknod(ctx, srcDir, "bigfile", TypeFile, 0644, 022, 0, "", &srcFile, nil); st != 0 {
		t.Fatalf("mknod bigfile: %s", st)
	}

	var slice1, slice2 uint64
	if st := m.NewSlice(ctx, &slice1); st != 0 {
		t.Fatalf("new slice1: %s", st)
	}
	if st := m.NewSlice(ctx, &slice2); st != 0 {
		t.Fatalf("new slice2: %s", st)
	}

	const chunkSize1 = uint32(4096)
	const chunkSize2 = uint32(8192)
	if st := m.Write(ctx, srcFile, 0, 0, Slice{Id: slice1, Size: chunkSize1, Off: 0, Len: chunkSize1}, time.Now()); st != 0 {
		t.Fatalf("write chunk 0: %s", st)
	}
	if st := m.Write(ctx, srcFile, 1, 0, Slice{Id: slice2, Size: chunkSize2, Off: 0, Len: chunkSize2}, time.Now()); st != 0 {
		t.Fatalf("write chunk 1: %s", st)
	}

	beforeRef1 := redisSliceRefCount(t, m, slice1, chunkSize1)
	beforeRef2 := redisSliceRefCount(t, m, slice2, chunkSize2)

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_multi_chunk: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		n := string(e.Name)
		if n == "." || n == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != 1 {
		t.Fatalf("expected 1 batch entry, got %d", len(batchEntries))
	}

	srcChunk0, err := m.rdb.LRange(ctx, m.chunkKey(srcFile, 0), 0, -1).Result()
	if err != nil {
		t.Fatalf("read src chunk 0: %v", err)
	}
	srcChunk1, err := m.rdb.LRange(ctx, m.chunkKey(srcFile, 1), 0, -1).Result()
	if err != nil {
		t.Fatalf("read src chunk 1: %v", err)
	}
	if len(srcChunk0) == 0 || len(srcChunk1) == 0 {
		t.Fatalf("source file should contain two non-empty chunks, got chunk0=%d chunk1=%d", len(srcChunk0), len(srcChunk1))
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone multi-chunk file: %s", st)
	}
	if cloned != 1 {
		t.Fatalf("BatchClone cloned count mismatch: want 1 got %d", cloned)
	}

	afterRef1 := redisSliceRefCount(t, m, slice1, chunkSize1)
	afterRef2 := redisSliceRefCount(t, m, slice2, chunkSize2)
	if afterRef1 != beforeRef1+1 {
		t.Fatalf("slice1 ref mismatch: before=%d after=%d want=%d", beforeRef1, afterRef1, beforeRef1+1)
	}
	if afterRef2 != beforeRef2+1 {
		t.Fatalf("slice2 ref mismatch: before=%d after=%d want=%d", beforeRef2, afterRef2, beforeRef2+1)
	}

	var dstIno Ino
	var dstAttr Attr
	if st := m.Lookup(ctx, dstDir, "bigfile", &dstIno, &dstAttr, false); st != 0 {
		t.Fatalf("lookup cloned bigfile: %s", st)
	}
	if dstAttr.Length <= ChunkSize {
		t.Fatalf("cloned file should span multiple chunks, length=%d chunkSize=%d", dstAttr.Length, ChunkSize)
	}

	dstChunk0, err := m.rdb.LRange(ctx, m.chunkKey(dstIno, 0), 0, -1).Result()
	if err != nil {
		t.Fatalf("read dst chunk 0: %v", err)
	}
	dstChunk1, err := m.rdb.LRange(ctx, m.chunkKey(dstIno, 1), 0, -1).Result()
	if err != nil {
		t.Fatalf("read dst chunk 1: %v", err)
	}
	if !reflect.DeepEqual(srcChunk0, dstChunk0) {
		t.Fatalf("chunk 0 data mismatch after clone")
	}
	if !reflect.DeepEqual(srcChunk1, dstChunk1) {
		t.Fatalf("chunk 1 data mismatch after clone")
	}
}

func TestRedisBatchCloneSkipsDeletedSource(t *testing.T) {
	m := newTestRedisMeta(t, 7)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_skip_deleted", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_skip_deleted: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_skip_deleted", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_skip_deleted: %s", st)
	}

	const fileCount = 1001
	for i := 0; i < fileCount; i++ {
		var ino Ino
		name := "file_" + strconv.Itoa(i)
		if st := m.Mknod(ctx, srcDir, name, TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
	}

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_skip_deleted: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		name := string(e.Name)
		if name == "." || name == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != fileCount {
		t.Fatalf("expected %d batch entries, got %d", fileCount, len(batchEntries))
	}

	deletedName := string(batchEntries[len(batchEntries)-1].Name)
	if st := m.Unlink(ctx, srcDir, deletedName); st != 0 {
		t.Fatalf("unlink %s: %s", deletedName, st)
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st != 0 {
		t.Fatalf("BatchClone skips deleted source: %s", st)
	}
	if cloned != fileCount-1 {
		t.Fatalf("BatchClone skip deleted count mismatch: got %d want %d", cloned, fileCount-1)
	}

	var dstEntries []*Entry
	if st := m.Readdir(ctx, dstDir, 1, &dstEntries); st != 0 {
		t.Fatalf("readdir dst_skip_deleted: %s", st)
	}
	clonedNames := 0
	for _, e := range dstEntries {
		name := string(e.Name)
		if name == "." || name == ".." {
			continue
		}
		clonedNames++
	}
	if clonedNames != fileCount-1 {
		t.Fatalf("dst_skip_deleted entry count mismatch: got %d want %d", clonedNames, fileCount-1)
	}

	var ino Ino
	var attr Attr
	if st := m.Lookup(ctx, dstDir, deletedName, &ino, &attr, false); st != syscall.ENOENT {
		t.Fatalf("deleted entry should not be cloned, got %s", st)
	}
}

func TestRedisBatchClonePartialFailureLeavesState(t *testing.T) {
	m := newTestRedisMeta(t, 15)
	ctx := Background()
	var srcDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "src_partial", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_partial: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "dst_partial", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst_partial: %s", st)
	}

	var srcFile Ino
	if st := m.Mknod(ctx, srcDir, "victim", TypeFile, 0644, 022, 0, "", &srcFile, nil); st != 0 {
		t.Fatalf("mknod victim: %s", st)
	}
	var sid uint64
	if st := m.NewSlice(ctx, &sid); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	const chunkSize = uint32(4096)
	if st := m.Write(ctx, srcFile, 0, 0, Slice{Id: sid, Size: chunkSize, Off: 0, Len: chunkSize}, time.Now()); st != 0 {
		t.Fatalf("write victim: %s", st)
	}

	var listed []*Entry
	if st := m.Readdir(ctx, srcDir, 1, &listed); st != 0 {
		t.Fatalf("readdir src_partial: %s", st)
	}
	var batchEntries []*Entry
	for _, e := range listed {
		n := string(e.Name)
		if n == "." || n == ".." {
			continue
		}
		batchEntries = append(batchEntries, e)
	}
	if len(batchEntries) != 1 {
		t.Fatalf("expected 1 batch entry, got %d", len(batchEntries))
	}

	var totalBefore, availBefore, iusedBefore, iavailBefore uint64
	if st := m.StatFS(ctx, RootInode, &totalBefore, &availBefore, &iusedBefore, &iavailBefore); st != 0 {
		t.Fatalf("StatFS before failure injection: %s", st)
	}
	usedBefore := totalBefore - availBefore

	// Fault injection: force sliceRef HINCRBY to fail with WRONGTYPE.
	if err := m.rdb.Set(ctx, m.sliceRefs(), "wrong-type", 0).Err(); err != nil {
		t.Fatalf("inject wrong type into %s: %v", m.sliceRefs(), err)
	}

	var cloned uint64
	st := m.getBase().BatchClone(ctx, srcDir, dstDir, batchEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
	if st == 0 {
		t.Fatalf("expected batch clone failure after WRONGTYPE injection")
	}
	if st == syscall.ENOTSUP {
		t.Fatalf("expected hard failure, got ENOTSUP fallback")
	}
	if cloned != 0 {
		t.Fatalf("count should not be incremented on failed BatchClone, got %d", cloned)
	}

	// Validate current behavior: failed call can still leave cloned state written.
	var leakedIno Ino
	var leakedAttr Attr
	if st := m.Lookup(ctx, dstDir, "victim", &leakedIno, &leakedAttr, false); st != 0 {
		t.Fatalf("expected leaked cloned entry after failed BatchClone, lookup got: %s", st)
	}

	var totalAfter, availAfter, iusedAfter, iavailAfter uint64
	if st := m.StatFS(ctx, RootInode, &totalAfter, &availAfter, &iusedAfter, &iavailAfter); st != 0 {
		t.Fatalf("StatFS after failed BatchClone: %s", st)
	}
	usedDelta := (totalAfter - availAfter) - usedBefore
	inodeDelta := iusedAfter - iusedBefore
	if usedDelta == 0 || inodeDelta == 0 {
		t.Fatalf("expected partial writes after failed BatchClone, got usedDelta=%d inodeDelta=%d", usedDelta, inodeDelta)
	}
	t.Logf("failed BatchClone left state: status=%s leakedIno=%d usedDelta=%d inodeDelta=%d", st, leakedIno, usedDelta, inodeDelta)
}

func TestRedisHscanToMap(t *testing.T) {
	m := newTestRedisMeta(t, 13)
	ctx := Background()

	// empty hash returns an empty map
	got, err := m.hscanToMap(ctx, "jfs_hscan_empty")
	if err != nil {
		t.Fatalf("hscanToMap empty: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected empty map, got %v", got)
	}

	// small hash returns all fields
	small := "jfs_hscan_small"
	if err := m.rdb.Del(ctx, small).Err(); err != nil {
		t.Fatalf("del %s: %v", small, err)
	}
	want := map[string]string{"a": "1", "b": "2", "c": "3"}
	if err := m.rdb.HSet(ctx, small, want).Err(); err != nil {
		t.Fatalf("hset %s: %v", small, err)
	}
	got, err = m.hscanToMap(ctx, small)
	if err != nil {
		t.Fatalf("hscanToMap small: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("small hash mismatch: want %v got %v", want, got)
	}

	// large hash spanning multiple HSCAN batches
	large := "jfs_hscan_large"
	if err := m.rdb.Del(ctx, large).Err(); err != nil {
		t.Fatalf("del %s: %v", large, err)
	}
	wantLarge := make(map[string]string, 20000)
	pairs := make([]interface{}, 0, 40000)
	for i := 0; i < 20000; i++ {
		f := fmt.Sprintf("field-%d", i)
		v := fmt.Sprintf("value-%d", i)
		wantLarge[f] = v
		pairs = append(pairs, f, v)
	}
	if err := m.rdb.HSet(ctx, large, pairs...).Err(); err != nil {
		t.Fatalf("hset %s: %v", large, err)
	}
	got, err = m.hscanToMap(ctx, large)
	if err != nil {
		t.Fatalf("hscanToMap large: %v", err)
	}
	if !reflect.DeepEqual(wantLarge, got) {
		t.Fatalf("large hash mismatch: want %d entries got %d entries", len(wantLarge), len(got))
	}
}

// cmdHook calls fn after each pipeline or single command, with the number of commands in it that have
// this name, and this key if it's not empty.
type cmdHook struct {
	name, key string
	fn        func(n int)
}

func (h *cmdHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *cmdHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		h.check(cmd)
		return err
	}
}

func (h *cmdHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		h.check(cmds...)
		return err
	}
}

func (h *cmdHook) check(cmds ...redis.Cmder) {
	n := 0
	for _, cmd := range cmds {
		if cmd.Name() == h.name && (h.key == "" || cmd.Args()[1] == h.key) {
			n++
		}
	}
	if n > 0 {
		h.fn(n)
	}
}

func TestRedisCloneCompactionRace(t *testing.T) {
	m := newTestRedisMeta(t, 12)
	other, err := newRedisMeta("redis", "127.0.0.1:6379/12", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	t.Cleanup(func() { _ = other.Shutdown() })
	testCloneCompactionRace(t, m, other, func(src Ino, fn func()) {
		m.rdb.AddHook(&cmdHook{name: "lrange", key: m.chunkKey(src, 0), fn: func(int) { fn() }})
	})
}

// The chunks are read in several pipelines, they must end up in the right place.
func TestRedisCloneManyChunks(t *testing.T) {
	m := newTestRedisMeta(t, 12)
	ctx := Background()
	var src, dst, cloned Ino
	if st := m.Mknod(ctx, RootInode, "src", TypeFile, 0644, 022, 0, "", &src, nil); st != 0 {
		t.Fatalf("mknod src: %s", st)
	}
	if st := m.Mknod(ctx, RootInode, "dst", TypeFile, 0644, 022, 0, "", &dst, nil); st != 0 {
		t.Fatalf("mknod dst: %s", st)
	}
	const size = 64 << 10
	ids := make(map[uint32]uint64)
	for _, indx := range []uint32{0, 999, 1000, 1001, 2000, 2500} {
		var id uint64
		if st := m.NewSlice(ctx, &id); st != 0 {
			t.Fatalf("new slice: %s", st)
		}
		if st := m.Write(ctx, src, indx, 0, Slice{Id: id, Size: size, Len: size}, time.Now()); st != 0 {
			t.Fatalf("write chunk %d: %s", indx, st)
		}
		ids[indx] = id
	}

	var count, total, copied uint64
	if st := m.Clone(ctx, RootInode, src, RootInode, "cloned", 0, 022, 1, &count, &total); st != 0 {
		t.Fatalf("clone: %s", st)
	}
	if st := m.Lookup(ctx, RootInode, "cloned", &cloned, &Attr{}, false); st != 0 {
		t.Fatalf("lookup clone: %s", st)
	}
	const length = 2500*ChunkSize + size
	if st := m.CopyFileRange(ctx, src, 0, dst, 0, length, 0, &copied, nil); st != 0 || copied != length {
		t.Fatalf("copy file range: %d bytes, %s", copied, st)
	}
	for _, ino := range []Ino{cloned, dst} {
		for indx := uint32(0); indx <= 2500; indx++ {
			ss, st := m.doRead(ctx, ino, indx)
			if st != 0 {
				t.Fatalf("read chunk %d: %s", indx, st)
			}
			var id uint64
			for _, s := range ss {
				id += s.id // holes have id 0
			}
			if id != ids[indx] {
				t.Fatalf("inode %d chunk %d: got slice %d, want %d", ino, indx, id, ids[indx])
			}
		}
	}
}

func TestRedisBatchCloneSplitsChunks(t *testing.T) {
	m := newTestRedisMeta(t, 12)
	ctx := Background()
	var srcDir Ino
	if st := m.Mkdir(ctx, RootInode, "src", 0777, 022, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src: %s", st)
	}
	const size = 64 << 10
	lastChunks := []uint32{400, 400, 400, 2500, 1}
	entries := make([]*Entry, len(lastChunks))
	ids := make([]map[uint32]uint64, len(lastChunks))
	for i, last := range lastChunks {
		name := fmt.Sprintf("f%d", i)
		var ino Ino
		if st := m.Mknod(ctx, srcDir, name, TypeFile, 0644, 022, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
		ids[i] = make(map[uint32]uint64)
		for _, indx := range []uint32{0, last / 2, last} {
			var id uint64
			if st := m.NewSlice(ctx, &id); st != 0 {
				t.Fatalf("new slice: %s", st)
			}
			if st := m.Write(ctx, ino, indx, 0, Slice{Id: id, Size: size, Len: size}, time.Now()); st != 0 {
				t.Fatalf("write %s: %s", name, st)
			}
			ids[i][indx] += id
		}
		entries[i] = &Entry{Inode: ino, Name: []byte(name), Attr: &Attr{}}
		if st := m.GetAttr(ctx, ino, entries[i].Attr); st != 0 {
			t.Fatalf("getattr %s: %s", name, st)
		}
	}

	var execs, reads int
	m.rdb.AddHook(&cmdHook{name: "exec", fn: func(n int) { execs += n }})
	m.rdb.AddHook(&cmdHook{name: "lrange", fn: func(n int) { reads = max(reads, n) }})
	for _, c := range []struct {
		name         string
		transactions int
	}{
		{"Attr", 4},   // the first two files together, each other file alone
		{"NoAttr", 1}, // as in changelog replay
	} {
		t.Run(c.name, func(t *testing.T) {
			var dstDir Ino
			if st := m.Mkdir(ctx, RootInode, "dst"+c.name, 0777, 022, 0, &dstDir, nil); st != 0 {
				t.Fatalf("mkdir dst: %s", st)
			}
			var listed []*Entry
			for _, i := range []int{0, 1, 2, 3, 4, 3} { // a listing can return an entry twice
				e := *entries[i]
				if c.name == "NoAttr" {
					e.Attr = nil
				}
				listed = append(listed, &e)
			}

			execs, reads = 0, 0
			var count uint64
			if st := m.BatchClone(ctx, srcDir, dstDir, listed, 0, 022, &count); st != 0 || count != uint64(len(entries)) {
				t.Fatalf("batch clone: %d files, %s", count, st)
			}
			if execs != c.transactions {
				t.Errorf("transactions: got %d, want %d", execs, c.transactions)
			}
			if reads != maxWatchChunks {
				t.Errorf("chunks in the biggest pipeline: got %d, want %d", reads, maxWatchChunks)
			}
			for i, e := range entries {
				var ino Ino
				var attr Attr
				if st := m.Lookup(ctx, dstDir, string(e.Name), &ino, &attr, false); st != 0 || attr.Length != e.Attr.Length {
					t.Fatalf("lookup %s: length %d, %s", e.Name, attr.Length, st)
				}
				for indx := uint32(0); indx <= lastChunks[i]; indx++ {
					ss, st := m.doRead(ctx, ino, indx)
					if st != 0 {
						t.Fatalf("read %s chunk %d: %s", e.Name, indx, st)
					}
					var id uint64
					for _, s := range ss {
						id += s.id
					}
					if id != ids[i][indx] {
						t.Fatalf("%s chunk %d: got slice %d, want %d", e.Name, indx, id, ids[i][indx])
					}
				}
			}
		})
	}

	// The first transaction is counted, also if the context is canceled before the next one.
	var quotaDir, dstDir Ino
	if st := m.Mkdir(ctx, RootInode, "quota", 0777, 022, 0, &quotaDir, nil); st != 0 {
		t.Fatalf("mkdir quota: %s", st)
	}
	if st := m.Mkdir(ctx, quotaDir, "dst", 0777, 022, 0, &dstDir, nil); st != 0 {
		t.Fatalf("mkdir dst: %s", st)
	}
	quota := &Quota{MaxSpace: -1, MaxInodes: -1}
	m.dirQuotas[uint64(quotaDir)] = quota
	delete(m.dirParents, dstDir) // a cloned directory is not cached
	m.rdb.AddHook(&cmdHook{name: "exec", fn: func(int) { ctx.Cancel() }})
	var count uint64
	if st := m.BatchClone(ctx, srcDir, dstDir, entries, 0, 022, &count); st != syscall.EINTR || count != 2 {
		t.Fatalf("canceled batch clone: %d files, %s", count, st)
	}
	if quota.newInodes != 2 {
		t.Errorf("inodes in the directory quota: got %d, want 2", quota.newInodes)
	}
}
