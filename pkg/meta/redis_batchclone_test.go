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
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"sync/atomic"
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

type failAfterFirstBatchCloneHook struct {
	enabled         atomic.Bool
	batch1Committed atomic.Bool
	triggered       atomic.Bool
	onFail          func() error
}

func (h *failAfterFirstBatchCloneHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *failAfterFirstBatchCloneHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.enabled.Load() && h.batch1Committed.Load() && cmd.Name() == "mget" {
			h.enabled.Store(false)
			h.batch1Committed.Store(false)
			h.triggered.Store(true)
			return h.onFail()
		}
		return next(ctx, cmd)
	}
}

func (h *failAfterFirstBatchCloneHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		// Batch 1 of doBatchClone commits 1000 files (2000+ commands in TxPipelined).
		if err == nil && h.enabled.Load() && !h.batch1Committed.Load() && len(cmds) >= 2000 {
			h.batch1Committed.Store(true)
		}
		return err
	}
}

func TestRedisBatchCloneMultiBatchFailureStatsAndQuota(t *testing.T) {
	m := newTestRedisMeta(t, 13)
	f := testFormat()
	f.UserGroupQuota = true
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %v", err)
	}
	if err := m.Init(f, true); err != nil {
		t.Fatalf("init meta: %v", err)
	}
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer m.CloseSession()

	ctx := Background()
	const fileOwnerUID = uint32(1001)
	const fileOwnerGID = uint32(1001)
	ownerCtx := WrapWithCancel(context.Background(), 0, fileOwnerUID, []uint32{fileOwnerGID})
	defer ownerCtx.Cancel()

	var srcDir, quotaDir, seedFile Ino
	if st := m.Mkdir(ctx, RootInode, "src_multi_batch", 0777, 0, 0, &srcDir, nil); st != 0 {
		t.Fatalf("mkdir src_multi_batch: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "quota_dst", 0777, 0, 0, &quotaDir, nil); st != 0 {
		t.Fatalf("mkdir quota_dst: %s", st)
	}
	if st := m.Mknod(ownerCtx, quotaDir, "seed", TypeFile, 0644, 0, 0, "", &seedFile, nil); st != 0 {
		t.Fatalf("mknod seed: %s", st)
	}
	if st := m.Truncate(ownerCtx, seedFile, 0, 5000, nil, false); st != 0 {
		t.Fatalf("truncate seed: %s", st)
	}

	const fileCount = 1001
	const fileSize = uint64(5000)
	orderedEntries := make([]*Entry, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		var ino Ino
		name := fmt.Sprintf("file_%04d", i)
		if st := m.Mknod(ownerCtx, srcDir, name, TypeFile, 0644, 0, 0, "", &ino, nil); st != 0 {
			t.Fatalf("mknod %s: %s", name, st)
		}
		if st := m.Truncate(ownerCtx, ino, 0, fileSize, nil, false); st != 0 {
			t.Fatalf("truncate %s: %s", name, st)
		}
		orderedEntries = append(orderedEntries, &Entry{
			Inode: ino,
			Name:  []byte(name),
			Attr:  &Attr{Typ: TypeFile},
		})
	}

	const quotaPath = "/quota_dst"
	uidKey := strconv.FormatUint(uint64(fileOwnerUID), 10)
	gidKey := strconv.FormatUint(uint64(fileOwnerGID), 10)
	if err := m.HandleQuota(ctx, QuotaSet, quotaPath, DirQuotaType, map[string]*Quota{
		quotaPath: {MaxSpace: 1 << 30, MaxInodes: 100000},
	}, false, false, false); err != nil {
		t.Fatalf("set dir quota: %v", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, uidKey, UserQuotaType, map[string]*Quota{
		uidKey: {MaxSpace: 1 << 30, MaxInodes: 100000},
	}, false, false, false); err != nil {
		t.Fatalf("set user quota: %v", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, gidKey, GroupQuotaType, map[string]*Quota{
		gidKey: {MaxSpace: 1 << 30, MaxInodes: 100000},
	}, false, false, false); err != nil {
		t.Fatalf("set group quota: %v", err)
	}
	m.getBase().loadQuotas()

	type snapshot struct {
		usedSpace     uint64
		usedInodes    uint64
		memUsedSpace  int64
		memUsedInodes int64
		dirStat       dirStat
		dirQuota      Quota
		userQuota     Quota
		groupQuota    Quota
	}
	takeSnapshot := func(t *testing.T, label string) snapshot {
		t.Helper()
		m.FlushSession()
		var total, avail, iused, iavail uint64
		if st := m.StatFS(ctx, RootInode, &total, &avail, &iused, &iavail); st != 0 {
			t.Fatalf("%s StatFS: %s", label, st)
		}
		ds, st := m.getBase().en.doGetDirStat(ctx, quotaDir, false)
		if st != 0 || ds == nil {
			t.Fatalf("%s doGetDirStat: stat=%+v st=%s", label, ds, st)
		}
		dqs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, quotaPath, DirQuotaType, dqs, false, false, false); err != nil {
			t.Fatalf("%s get dir quota: %v", label, err)
		}
		uqs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, uidKey, UserQuotaType, uqs, false, false, false); err != nil {
			t.Fatalf("%s get user quota: %v", label, err)
		}
		gqs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, gidKey, GroupQuotaType, gqs, false, false, false); err != nil {
			t.Fatalf("%s get group quota: %v", label, err)
		}
		return snapshot{
			usedSpace:     total - avail,
			usedInodes:    iused,
			memUsedSpace:  atomic.LoadInt64(&m.usedSpace),
			memUsedInodes: atomic.LoadInt64(&m.usedInodes),
			dirStat:       *ds,
			dirQuota:      Quota{UsedSpace: dqs[quotaPath].UsedSpace, UsedInodes: dqs[quotaPath].UsedInodes},
			userQuota:     Quota{UsedSpace: uqs[uidKey].UsedSpace, UsedInodes: uqs[uidKey].UsedInodes},
			groupQuota:    Quota{UsedSpace: gqs[gidKey].UsedSpace, UsedInodes: gqs[gidKey].UsedInodes},
		}
	}
	assertEqualSnapshot := func(t *testing.T, label string, want, got snapshot) {
		t.Helper()
		if got.usedSpace != want.usedSpace || got.usedInodes != want.usedInodes {
			t.Fatalf("%s StatFS drift: got space=%d inodes=%d, want space=%d inodes=%d",
				label, got.usedSpace, got.usedInodes, want.usedSpace, want.usedInodes)
		}
		if got.memUsedSpace != want.memUsedSpace || got.memUsedInodes != want.memUsedInodes {
			t.Fatalf("%s in-memory stats drift: got space=%d inodes=%d, want space=%d inodes=%d",
				label, got.memUsedSpace, got.memUsedInodes, want.memUsedSpace, want.memUsedInodes)
		}
		if got.dirStat != want.dirStat {
			t.Fatalf("%s dirStat drift: got %+v, want %+v", label, got.dirStat, want.dirStat)
		}
		if got.dirQuota != want.dirQuota {
			t.Fatalf("%s dirQuota drift: got %+v, want %+v", label, got.dirQuota, want.dirQuota)
		}
		if got.userQuota != want.userQuota {
			t.Fatalf("%s userQuota drift: got %+v, want %+v", label, got.userQuota, want.userQuota)
		}
		if got.groupQuota != want.groupQuota {
			t.Fatalf("%s groupQuota drift: got %+v, want %+v", label, got.groupQuota, want.groupQuota)
		}
	}

	hook := &failAfterFirstBatchCloneHook{}
	m.rdb.AddHook(hook)

	t.Run("CloneCleanupAfterSecondBatchError", func(t *testing.T) {
		before := takeSnapshot(t, "before Clone error")
		hook.onFail = func() error { return errors.New("injected batch 2 error") }
		hook.batch1Committed.Store(false)
		hook.triggered.Store(false)
		hook.enabled.Store(true)
		defer hook.enabled.Store(false)

		var count, total uint64
		st := m.Clone(ctx, RootInode, srcDir, quotaDir, "clone_fail_err", CLONE_MODE_PRESERVE_ATTR, 022, 1, &count, &total)
		if st == 0 {
			t.Fatalf("expected Clone failure when second batch fails")
		}
		if !hook.triggered.Load() {
			t.Fatalf("expected second-batch failure hook to trigger after batch 1 committed")
		}
		after := takeSnapshot(t, "after Clone cleanup")
		assertEqualSnapshot(t, "CloneCleanupAfterSecondBatchError", before, after)
	})

	t.Run("CloneCleanupAfterSecondBatchCancel", func(t *testing.T) {
		before := takeSnapshot(t, "before Clone cancel")
		cloneCtx := WrapWithCancel(context.Background(), 0, 0, []uint32{0})
		defer cloneCtx.Cancel()
		hook.onFail = func() error {
			cloneCtx.Cancel()
			return context.Canceled
		}
		hook.batch1Committed.Store(false)
		hook.triggered.Store(false)
		hook.enabled.Store(true)
		defer hook.enabled.Store(false)

		var count, total uint64
		st := m.Clone(cloneCtx, RootInode, srcDir, quotaDir, "clone_fail_cancel", CLONE_MODE_PRESERVE_ATTR, 022, 1, &count, &total)
		if st == 0 {
			t.Fatalf("expected Clone failure when second batch is canceled")
		}
		if !hook.triggered.Load() {
			t.Fatalf("expected second-batch cancel hook to trigger after batch 1 committed")
		}
		// Delayed detached-node cleanup runs with a fresh context after the canceled Clone exits.
		m.CleanupDetachedNodesBefore(ctx, time.Now().Add(time.Minute), nil)
		after := takeSnapshot(t, "after detached cleanup")
		assertEqualSnapshot(t, "CloneCleanupAfterSecondBatchCancel", before, after)
	})

	t.Run("DirectBatchCloneSecondBatchEACCES", func(t *testing.T) {
		// Make the 1001st entry unreadable by ownerCtx so batch 1 (1000 files) commits and batch 2 fails with EACCES.
		unreadableIno := orderedEntries[fileCount-1].Inode
		if st := m.SetAttr(ctx, unreadableIno, SetAttrUID|SetAttrGID|SetAttrMode, 0, &Attr{Uid: 0, Gid: 0, Mode: 0}); st != 0 {
			t.Fatalf("setattr unreadable: %s", st)
		}
		defer m.SetAttr(ctx, unreadableIno, SetAttrUID|SetAttrGID|SetAttrMode, 0, &Attr{Uid: fileOwnerUID, Gid: fileOwnerGID, Mode: 0644})

		var dstSub Ino
		if st := m.Mkdir(ctx, quotaDir, "direct_partial", 0777, 0, 0, &dstSub, nil); st != 0 {
			t.Fatalf("mkdir direct_partial: %s", st)
		}
		before := takeSnapshot(t, "before direct BatchClone")

		var cloned uint64
		st := m.getBase().BatchClone(ownerCtx, srcDir, dstSub, orderedEntries, CLONE_MODE_PRESERVE_ATTR, 022, &cloned)
		if st != syscall.EACCES {
			t.Fatalf("BatchClone with unreadable second batch: got %s, want EACCES", st)
		}
		if cloned != 1000 {
			t.Fatalf("BatchClone partial count: got %d, want 1000", cloned)
		}

		mid := takeSnapshot(t, "after partial direct BatchClone")
		wantSpaceDelta := int64(1000) * align4K(fileSize)
		wantInodeDelta := int64(1000)
		if int64(mid.usedSpace-before.usedSpace) != wantSpaceDelta || int64(mid.usedInodes-before.usedInodes) != wantInodeDelta {
			t.Fatalf("StatFS after partial BatchClone: got delta=(%d,%d), want (%d,%d)",
				mid.usedSpace-before.usedSpace, mid.usedInodes-before.usedInodes, wantSpaceDelta, wantInodeDelta)
		}
		if mid.memUsedSpace-before.memUsedSpace != wantSpaceDelta || mid.memUsedInodes-before.memUsedInodes != wantInodeDelta {
			t.Fatalf("in-memory stats after partial BatchClone: got delta=(%d,%d), want (%d,%d)",
				mid.memUsedSpace-before.memUsedSpace, mid.memUsedInodes-before.memUsedInodes, wantSpaceDelta, wantInodeDelta)
		}
		if mid.dirQuota.UsedSpace-before.dirQuota.UsedSpace != wantSpaceDelta || mid.dirQuota.UsedInodes-before.dirQuota.UsedInodes != wantInodeDelta {
			t.Fatalf("dirQuota after partial BatchClone: got delta=(%d,%d), want (%d,%d)",
				mid.dirQuota.UsedSpace-before.dirQuota.UsedSpace, mid.dirQuota.UsedInodes-before.dirQuota.UsedInodes, wantSpaceDelta, wantInodeDelta)
		}
		if mid.userQuota.UsedSpace-before.userQuota.UsedSpace != wantSpaceDelta || mid.userQuota.UsedInodes-before.userQuota.UsedInodes != wantInodeDelta {
			t.Fatalf("userQuota after partial BatchClone: got delta=(%d,%d), want (%d,%d)",
				mid.userQuota.UsedSpace-before.userQuota.UsedSpace, mid.userQuota.UsedInodes-before.userQuota.UsedInodes, wantSpaceDelta, wantInodeDelta)
		}
		if mid.groupQuota.UsedSpace-before.groupQuota.UsedSpace != wantSpaceDelta || mid.groupQuota.UsedInodes-before.groupQuota.UsedInodes != wantInodeDelta {
			t.Fatalf("groupQuota after partial BatchClone: got delta=(%d,%d), want (%d,%d)",
				mid.groupQuota.UsedSpace-before.groupQuota.UsedSpace, mid.groupQuota.UsedInodes-before.groupQuota.UsedInodes, wantSpaceDelta, wantInodeDelta)
		}
		dstStat, dstSt := m.getBase().en.doGetDirStat(ctx, dstSub, false)
		wantDstStat := dirStat{length: int64(1000) * int64(fileSize), space: wantSpaceDelta, inodes: wantInodeDelta}
		if dstSt != 0 || dstStat == nil || *dstStat != wantDstStat {
			t.Fatalf("dstSub dirStat after partial BatchClone: got %+v (%s), want %+v", dstStat, dstSt, wantDstStat)
		}

		// Removing direct_partial removes the 1000 committed entries and the directory itself.
		if st := m.Remove(ctx, quotaDir, "direct_partial", true, RmrDefaultThreads, nil); st != 0 {
			t.Fatalf("remove direct_partial: %s", st)
		}
		after := takeSnapshot(t, "after removing direct_partial")
		// Account for removing the empty direct_partial dir itself (which was created before 'before').
		wantAfter := before
		wantAfter.usedSpace -= uint64(align4K(0))
		wantAfter.usedInodes--
		wantAfter.memUsedSpace -= align4K(0)
		wantAfter.memUsedInodes--
		wantAfter.dirStat.space -= align4K(0)
		wantAfter.dirStat.inodes--
		wantAfter.dirQuota.UsedSpace -= align4K(0)
		wantAfter.dirQuota.UsedInodes--
		assertEqualSnapshot(t, "DirectBatchCloneSecondBatchEACCES", wantAfter, after)
	})
}
