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
	"context"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testQuota(t *testing.T, m Meta) {
	if err := m.NewSession(true); err != nil {
		t.Fatalf("New session: %s", err)
	}
	defer m.CloseSession()
	ctx := Background()
	var inode, parent Ino
	var attr Attr

	_ = m.Remove(ctx, RootInode, "quota", true, 10, nil)
	if st := m.Mkdir(ctx, RootInode, "quota", 0755, 0, 0, &parent, &attr); st != 0 {
		t.Fatalf("Mkdir quota: %s", st)
	}
	p := "/quota"
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 2 << 30, MaxInodes: 6}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set %s: %s", p, err)
	}
	m.getBase().loadQuotas()
	if st := m.Mkdir(ctx, parent, "d1", 0755, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("Mkdir quota/d1: %s", st)
	}
	p = "/quota/d1"
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 1 << 30, MaxInodes: 5}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota %s: %s", p, err)
	}
	m.getBase().loadQuotas()
	if st := m.Create(ctx, inode, "f1", 0644, 0, 0, nil, &attr); st != 0 {
		t.Fatalf("Create quota/d1/f1: %s", st)
	}
	if st := m.Mkdir(ctx, parent, "d2", 0755, 0, 0, &parent, &attr); st != 0 {
		t.Fatalf("Mkdir quota/d2: %s", st)
	}
	if st := m.Mkdir(ctx, parent, "d22", 0755, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("Mkdir quota/d2/d22: %s", st)
	}
	p = "/quota/d2/d22"
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 1 << 30, MaxInodes: 5}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota %s: %s", p, err)
	}
	m.getBase().loadQuotas()
	// parent -> d2, inode -> d22
	if st := m.Create(ctx, parent, "f2", 0644, 0, 0, nil, &attr); st != 0 {
		t.Fatalf("Create quota/d2/f2: %s", st)
	}
	if st := m.Create(ctx, inode, "f22", 0644, 0, 0, nil, &attr); st != 0 {
		t.Fatalf("Create quota/d22/f22: %s", st)
	}
	time.Sleep(time.Second * 5)

	qs := make(map[string]*Quota)
	p = "/quota"
	if err := m.HandleQuota(ctx, QuotaGet, p, DirQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get %s: %s", p, err)
	} else if q := qs[p]; q.MaxSpace != 2<<30 || q.MaxInodes != 6 || q.UsedSpace != 6*4<<10 || q.UsedInodes != 6 {
		t.Fatalf("HandleQuota get %s: %+v", p, q)
	}
	delete(qs, p)
	p = "/quota/d1"
	if err := m.HandleQuota(ctx, QuotaGet, p, DirQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get %s: %s", p, err)
	} else if q := qs[p]; q.MaxSpace != 1<<30 || q.MaxInodes != 5 || q.UsedSpace != 4<<10 || q.UsedInodes != 1 {
		t.Fatalf("HandleQuota get %s: %+v", p, q)
	}
	delete(qs, p)
	p = "/quota/d2/d22"
	if err := m.HandleQuota(ctx, QuotaGet, p, DirQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get %s: %s", p, err)
	} else if q := qs[p]; q.MaxSpace != 1<<30 || q.MaxInodes != 5 || q.UsedSpace != 4<<10 || q.UsedInodes != 1 {
		t.Fatalf("HandleQuota get %s: %+v", p, q)
	}
	delete(qs, p)

	if err := m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota list: %s", err)
	} else {
		if len(qs) != 3 {
			t.Fatalf("HandleQuota list bad result: %d", len(qs))
		}
	}

	getUsedInodes := func(path string) int64 {
		m.getBase().doFlushQuotas()
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, path, DirQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota list: %s", err)
		}
		return qs[path].UsedInodes
	}

	// unlink opened file
	var nInode Ino
	if st := m.Lookup(ctx, parent, "f2", &nInode, &attr, false); st != 0 {
		t.Fatalf("Lookup quota/d2/f2: %s", st)
	}

	if st := m.Open(ctx, nInode, 0, &attr); st != 0 {
		t.Fatalf("Open quota/d2/f2: %s", st)
	}

	if st := m.Unlink(ctx, parent, "f2"); st != 0 {
		t.Fatalf("Unlink quota/d2/f2 err: %s", st)
	}

	// the unlinked file no longer counts against /quota
	p = "/quota"
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 64 << 10, MaxInodes: 6}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set %s: %s", p, err)
	}
	m.getBase().loadQuotas()
	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("NewSlice: %s", st)
	}
	if st := m.Write(ctx, nInode, 0, 0, Slice{Id: sliceId, Size: 1 << 20, Len: 1 << 20}, time.Now()); st != 0 {
		t.Fatalf("Write unlinked quota/d2/f2: %s", st)
	}
	if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 2 << 30, MaxInodes: 6}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set %s: %s", p, err)
	}
	m.getBase().loadQuotas()

	if st := m.Close(ctx, nInode); st != 0 {
		t.Fatalf("Close quota/d2/f2: %s", st)
	}

	if used := getUsedInodes("/quota"); used != 5 {
		t.Fatalf("used inodes of /quota should be 5, but got %d", used)
	}

	// rename opened file
	if st := m.Lookup(ctx, inode, "f22", &nInode, &attr, false); st != 0 {
		t.Fatalf("Lookup quota/d2/d22/f22: %s", st)
	}

	if st := m.Open(ctx, nInode, 0, &attr); st != 0 {
		t.Fatalf("Open quota/d2/d22/f22: %s", st)
	}

	if st := m.Rename(ctx, inode, "f22", inode, "f23", 0, &nInode, nil); st != 0 {
		t.Fatalf("Rename quota/d2/d22/f22 to quota/d2/d22/f23 err: %s", st)
	}

	if st := m.Close(ctx, nInode); st != 0 {
		t.Fatalf("Close quota/d2/d22/f23: %s", st)
	}

	if used := getUsedInodes("/quota"); used != 5 {
		t.Fatalf("used inodes of /quota should be 5, but got %d", used)
	}

	if st := m.Create(ctx, parent, "f3", 0644, 0, 0, &nInode, &attr); st != 0 {
		t.Fatalf("Create quota/d2/f3: %s", st)
	}

	if err := m.HandleQuota(ctx, QuotaDel, "/quota/d1", DirQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("HandleQuota del /quota/d1: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaDel, "/quota/d2", DirQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("HandleQuota del /quota/d2: %s", err)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota list: %s", err)
	} else {
		if len(qs) != 2 {
			t.Fatalf("HandleQuota list bad result: %d", len(qs))
		}
	}
	m.getBase().loadQuotas()
	if st := m.Create(ctx, parent, "f4", 0644, 0, 0, nil, &attr); st != syscall.EDQUOT {
		t.Fatalf("Create quota/d22/f4: %s", st)
	}

	t.Run("SubdirQuota", func(t *testing.T) {
		const path = "/quota-subdir"
		var parent, inode Ino
		if st := m.Mkdir(ctx, RootInode, "quota-subdir", 0755, 0, 0, &parent, nil); st != 0 {
			t.Fatalf("Mkdir quota-subdir: %s", st)
		}
		if err := m.HandleQuota(ctx, QuotaSet, path, DirQuotaType, map[string]*Quota{path: {MaxInodes: 2}}, false, false, false); err != nil {
			t.Fatalf("Set quota: %s", err)
		}
		defer m.HandleQuota(ctx, QuotaDel, path, DirQuotaType, nil, false, false, false)
		base := m.getBase()
		base.loadQuotas()
		defer base.chroot(base.root)
		if st := m.Chroot(ctx, path, false); st != 0 {
			t.Fatalf("Chroot: %s", st)
		}

		if st := m.Mkdir(ctx, RootInode, "d", 0755, 0, 0, &inode, nil); st != 0 {
			t.Fatalf("Mkdir d: %s", st)
		}
		if st := m.Create(ctx, inode, "f", 0644, 0, 0, nil, nil); st != 0 {
			t.Fatalf("Create d/f: %s", st)
		}
		base.doFlushQuotas()
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, path, DirQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("Get quota: %s", err)
		}
		if q := qs[path]; q.UsedInodes != 2 || q.UsedSpace != 2*4<<10 {
			t.Errorf("Subdir quota: got %+v, want 2 inodes and 8192 bytes", q)
		}
		if st := m.Create(ctx, inode, "overflow", 0644, 0, 0, nil, nil); st != syscall.EDQUOT {
			t.Errorf("Create d/overflow: got %s, want %s", st, syscall.EDQUOT)
		}
	})

	t.Run("FlushAfterRmdir", func(t *testing.T) {
		var parent, inode Ino
		var attr Attr

		_ = m.Remove(ctx, RootInode, "qrmdir", true, 10, nil)
		if st := m.Mkdir(ctx, RootInode, "qrmdir", 0755, 0, 0, &parent, &attr); st != 0 {
			t.Fatalf("Mkdir qrmdir: %s", st)
		}
		if st := m.Mkdir(ctx, parent, "d", 0755, 0, 0, &inode, &attr); st != 0 {
			t.Fatalf("Mkdir qrmdir/d: %s", st)
		}
		for _, p := range []string{"/qrmdir", "/qrmdir/d"} {
			if err := m.HandleQuota(ctx, QuotaSet, p, DirQuotaType, map[string]*Quota{p: {MaxSpace: 1 << 30, MaxInodes: 100}}, true, false, false); err != nil {
				t.Fatalf("HandleQuota set %s: %s", p, err)
			}
		}
		m.getBase().loadQuotas()
		for i := 0; i < 3; i++ {
			if st := m.Create(ctx, inode, fmt.Sprintf("f%d", i), 0644, 0, 0, nil, &attr); st != 0 {
				t.Fatalf("Create qrmdir/d/f%d: %s", i, st)
			}
		}
		m.getBase().doFlushQuotas()

		// The unlinks leave negative usage of d pending until the next flush.
		var count uint64
		if st := m.Remove(ctx, parent, "d", true, 10, &count); st != 0 {
			t.Fatalf("Remove qrmdir/d: %s", st)
		}
		m.getBase().doFlushQuotas()

		if q, err := m.getBase().en.doGetQuota(ctx, DirQuotaType, uint64(inode)); err != nil {
			t.Fatalf("get quota of removed dir: %s", err)
		} else if q != nil {
			t.Fatalf("quota of removed dir is recreated by flush: %+v", q)
		}
		if r, ok := m.(*redisMeta); ok {
			for _, key := range []string{r.dirQuotaKey(), r.dirQuotaUsedSpaceKey(), r.dirQuotaUsedInodesKey()} {
				if found, err := r.rdb.HExists(ctx, key, inode.String()).Result(); err != nil || found {
					t.Fatalf("field %s of removed dir in %s: found %t, err %v", inode, key, found, err)
				}
			}
		}
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, "/qrmdir", DirQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get /qrmdir: %s", err)
		} else if q := qs["/qrmdir"]; q.UsedSpace != 0 || q.UsedInodes != 0 {
			t.Fatalf("usage of /qrmdir after removing d: %+v", q)
		}
		if err := m.HandleQuota(ctx, QuotaDel, "/qrmdir", DirQuotaType, nil, false, false, false); err != nil {
			t.Fatalf("HandleQuota del /qrmdir: %s", err)
		}
		if st := m.Rmdir(ctx, RootInode, "qrmdir"); st != 0 {
			t.Fatalf("Rmdir qrmdir: %s", st)
		}
	})
}

// TestQuotaEdgeCases
func TestQuotaEdgeCases(t *testing.T) {
	m := &baseMeta{}

	m.userQuotas = make(map[uint64]*Quota)
	m.groupQuotas = make(map[uint64]*Quota)
	m.quotaMu = sync.RWMutex{}

	m.setFormat(&Format{
		UserGroupQuota: true,
	})

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(2001)
	operatorUid := uint32(1002)
	operatorGid := uint32(2002)

	t.Log("Testing inodes-only quota limit...")
	m.userQuotas[uint64(fileOwnerUid)] = &Quota{MaxSpace: 0, MaxInodes: 3}
	m.groupQuotas[uint64(fileOwnerGid)] = &Quota{MaxSpace: 0, MaxInodes: 5}

	operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}

	if err := m.checkQuota(operatorCtx, 10*1024*1024, 0, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass for large space usage (no space limit), got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 0, 4, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding inodes limit, got: %s", err)
	}

	t.Log("Testing space-only quota limit...")
	m.userQuotas[uint64(fileOwnerUid)] = &Quota{MaxSpace: 1024 * 1024, MaxInodes: 0}
	m.groupQuotas[uint64(fileOwnerGid)] = &Quota{MaxSpace: 2 * 1024 * 1024, MaxInodes: 0}

	if err := m.checkQuota(operatorCtx, 0, 100, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass for large inodes usage (no inodes limit), got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 2*1024*1024, 0, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding space limit, got: %s", err)
	}

	t.Log("Testing mixed quota limits...")
	m.userQuotas[uint64(fileOwnerUid)] = &Quota{MaxSpace: 0, MaxInodes: 2}
	m.groupQuotas[uint64(fileOwnerGid)] = &Quota{MaxSpace: 1024 * 1024, MaxInodes: 0}

	if err := m.checkQuota(operatorCtx, 512*1024, 3, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding user inodes limit, got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 2*1024*1024, 1, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding group space limit, got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 512*1024, 1, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass when within both limits, got: %s", err)
	}
}

// TestCheckQuotaFileOwner
func TestCheckQuotaFileOwner(t *testing.T) {
	m := &baseMeta{}

	m.userQuotas = make(map[uint64]*Quota)
	m.groupQuotas = make(map[uint64]*Quota)
	m.quotaMu = sync.RWMutex{}

	m.setFormat(&Format{
		UserGroupQuota: true,
	})

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(2001)
	operatorUid := uint32(1002)
	operatorGid := uint32(2002)

	m.userQuotas[uint64(fileOwnerUid)] = &Quota{MaxSpace: 1 << 20, MaxInodes: 5}
	m.groupQuotas[uint64(fileOwnerGid)] = &Quota{MaxSpace: 2 << 20, MaxInodes: 10}

	operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}

	if err := m.checkQuota(operatorCtx, 1024, 1, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass for file owner's quota, got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 2<<20, 1, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding file owner's user quota, got: %s", err)
	}

	if err := m.checkQuota(operatorCtx, 1024, 15, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding file owner's group quota, got: %s", err)
	}

	m.userQuotas[uint64(fileOwnerUid)] = &Quota{MaxSpace: 0, MaxInodes: 0}
	if err := m.checkQuota(operatorCtx, 1, 1, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass when quota is zero (unlimited), got: %s", err)
	}

	delete(m.userQuotas, uint64(fileOwnerUid))
	delete(m.groupQuotas, uint64(fileOwnerGid))
	if err := m.checkQuota(operatorCtx, 1024, 1, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass when no quota limits, got: %s", err)
	}
}

// testCheckQuotaFileOwnerSimple
func testCheckQuotaFileOwnerSimple(t *testing.T, m Meta) {
	ctx := Background()
	parent := RootInode

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(1001)
	operatorUid := uint32(1002)
	operatorGid := uint32(1002)

	format := m.getBase().getFormat()
	format.UserGroupQuota = true

	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 4096, MaxInodes: 5}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota: %s", err)
	}
	m.getBase().loadQuotas()

	var fileInode Ino
	var attr Attr
	if st := m.Create(ctx, parent, "testfile", 0644, 0, 0, &fileInode, &attr); st != 0 {
		t.Fatalf("Create testfile: %s", st)
	}
	if st := m.SetAttr(ctx, fileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
		t.Fatalf("SetAttr UID and GID: %s", st)
	}

	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("NewSlice: %s", st)
	}
	slice := Slice{Id: sliceId, Size: 4096, Len: 4096}
	operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}

	if st := m.Write(operatorCtx, fileInode, 0, 0, slice, time.Now()); st != 0 {
		t.Fatalf("First write should succeed: %s", st)
	}

	var sliceId2 uint64
	if st := m.NewSlice(ctx, &sliceId2); st != 0 {
		t.Fatalf("NewSlice for second write: %s", st)
	}
	slice2 := Slice{Id: sliceId2, Size: 4096, Len: 4096}
	if st := m.Write(operatorCtx, fileInode, 1, 0, slice2, time.Now()); st != syscall.EDQUOT {
		t.Fatalf("Second write should fail with EDQUOT, got: %s", st)
	}

	m.CloseSession()
}

// testQuotaEdgeCases
func testQuotaEdgeCases(t *testing.T, m Meta) {
	ctx := Background()

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(1001)
	operatorUid := uint32(1002)
	operatorGid := uint32(2002)

	format := m.getBase().getFormat()
	format.UserGroupQuota = true

	t.Log("Testing inodes-only quota limit...")
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 0, MaxInodes: 2}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set inodes-only quota: %s", err)
	}
	m.getBase().loadQuotas()

	operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}

	if err := m.getBase().checkQuota(operatorCtx, 10*1024*1024, 0, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass for large space usage (no space limit), got: %s", err)
	}

	if err := m.getBase().checkQuota(operatorCtx, 0, 3, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding inodes limit, got: %s", err)
	}

	t.Log("Testing space-only quota limit...")
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1024 * 1024, MaxInodes: 0}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set space-only quota: %s", err)
	}
	m.getBase().loadQuotas()

	if err := m.getBase().checkQuota(operatorCtx, 0, 100, fileOwnerUid, fileOwnerGid); err != 0 {
		t.Fatalf("checkQuota should pass for large inodes usage (no inodes limit), got: %s", err)
	}

	if err := m.getBase().checkQuota(operatorCtx, 2*1024*1024, 0, fileOwnerUid, fileOwnerGid); err != syscall.EDQUOT {
		t.Fatalf("checkQuota should fail with EDQUOT when exceeding space limit, got: %s", err)
	}
}

// testQuotaEdgeCasesComplex
func testQuotaEdgeCasesComplex(t *testing.T, m Meta) {
	ctx := Background()
	parent := RootInode

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(1001)
	operatorUid := uint32(1002)
	operatorGid := uint32(1002)

	format := m.getBase().getFormat()
	format.UserGroupQuota = true

	t.Log("Testing inodes-only quota limit...")
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 0, MaxInodes: 2}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set inodes-only quota: %s", err)
	}
	m.getBase().loadQuotas()

	var fileInode Ino
	var attr Attr
	if st := m.Create(ctx, parent, "testfile_inodes", 0644, 0, 0, &fileInode, &attr); st != 0 {
		t.Fatalf("Create testfile_inodes: %s", st)
	}
	if st := m.SetAttr(ctx, fileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
		t.Fatalf("SetAttr UID and GID: %s", st)
	}

	operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
	for i := 0; i < 5; i++ {
		var sliceId uint64
		if st := m.NewSlice(ctx, &sliceId); st != 0 {
			t.Fatalf("NewSlice %d: %s", i, st)
		}
		slice := Slice{Id: sliceId, Size: 1024 * 1024, Len: 1024 * 1024}
		if st := m.Write(operatorCtx, fileInode, uint32(i), uint32(i*1024*1024), slice, time.Now()); st != 0 {
			t.Fatalf("Write %d should succeed (no space limit), got: %s", i, st)
		}
	}

	var newFileInode Ino
	if st := m.Create(ctx, parent, "testfile_inodes2", 0644, 0, 0, &newFileInode, &attr); st != syscall.EDQUOT {
		t.Fatalf("Create should fail with EDQUOT (inodes limit exceeded), got: %s", st)
	}

	t.Log("Testing space-only quota limit...")
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1024 * 1024, MaxInodes: 0}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set space-only quota: %s", err)
	}
	m.getBase().loadQuotas()

	if st := m.Create(ctx, parent, "testfile_space", 0644, 0, 0, &fileInode, &attr); st != 0 {
		t.Fatalf("Create testfile_space: %s", st)
	}
	if st := m.SetAttr(ctx, fileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
		t.Fatalf("SetAttr UID and GID: %s", st)
	}

	for i := 0; i < 10; i++ {
		var newFileInode Ino
		if st := m.Create(ctx, parent, fmt.Sprintf("testfile_space_%d", i), 0644, 0, 0, &newFileInode, &attr); st != 0 {
			t.Fatalf("Create file %d should succeed (no inodes limit), got: %s", i, st)
		}
		if st := m.SetAttr(ctx, newFileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for file %d: %s", i, st)
		}
	}

	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("NewSlice for space test: %s", st)
	}
	slice := Slice{Id: sliceId, Size: 2 * 1024 * 1024, Len: 2 * 1024 * 1024}
	if st := m.Write(operatorCtx, fileInode, 0, 0, slice, time.Now()); st != syscall.EDQUOT {
		t.Fatalf("Write should fail with EDQUOT (space limit exceeded), got: %s", st)
	}
}

func testCheckQuotaFileOwner(t *testing.T, m Meta) {
	if err := m.NewSession(true); err != nil {
		t.Fatalf("New session: %s", err)
	}
	defer m.CloseSession()
	ctx := Background()
	var parent Ino
	var attr Attr

	if st := m.Mkdir(ctx, RootInode, "checkquota", 0755, 0, 0, &parent, &attr); st != 0 {
		t.Fatalf("Mkdir checkquota: %s", st)
	}

	fileOwnerUid := uint32(1001)
	fileOwnerGid := uint32(2001)
	operatorUid := uint32(1002)
	operatorGid := uint32(2002)

	t.Run("FileOwnerQuotaCheck", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1 << 20, MaxInodes: 5}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set user quota for file owner uid %d: %s", fileOwnerUid, err)
		}
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerGid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerGid): {MaxSpace: 2 << 20, MaxInodes: 10}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set group quota for file owner gid %d: %s", fileOwnerGid, err)
		}
		m.getBase().loadQuotas()

		var fileInode Ino
		if st := m.Create(ctx, parent, "ownerfile", 0644, 0, 0, &fileInode, &attr); st != 0 {
			t.Fatalf("Create ownerfile: %s", st)
		}
		if st := m.SetAttr(ctx, fileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for ownerfile: %s", st)
		}

		var checkAttr Attr
		if st := m.GetAttr(ctx, fileInode, &checkAttr); st != 0 {
			t.Fatalf("GetAttr for ownerfile: %s", st)
		}
		if checkAttr.Uid != fileOwnerUid || checkAttr.Gid != fileOwnerGid {
			t.Fatalf("File owner not set correctly: expected uid=%d gid=%d, got uid=%d gid=%d",
				fileOwnerUid, fileOwnerGid, checkAttr.Uid, checkAttr.Gid)
		}

		var sliceId uint64
		if st := m.NewSlice(ctx, &sliceId); st != 0 {
			t.Fatalf("NewSlice: %s", st)
		}
		testSlice := Slice{Id: sliceId, Size: 1024, Len: 1024}

		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		if st := m.Write(operatorCtx, fileInode, 0, 0, testSlice, time.Now()); st != 0 {
			t.Fatalf("Write to ownerfile by different user: %s", st)
		}

		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get user quota: %s", err)
		}
		if q := qs[fmt.Sprintf("%d", fileOwnerUid)]; q.UsedSpace < 1024 {
			t.Fatalf("User quota used space should be >= 1024, got %d", q.UsedSpace)
		}

		qs = make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", fileOwnerGid), GroupQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get group quota: %s", err)
		}
		if q := qs[fmt.Sprintf("%d", fileOwnerGid)]; q.UsedSpace < 1024 {
			t.Fatalf("Group quota used space should be >= 1024, got %d", q.UsedSpace)
		}
	})

	t.Run("QuotaExceededByFileOwner", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1024, MaxInodes: 2}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set strict user quota: %s", err)
		}
		m.getBase().loadQuotas()

		var newFileInode Ino
		if st := m.Create(ctx, parent, "strictfile", 0644, 0, 0, &newFileInode, &attr); st != 0 {
			t.Fatalf("Create strictfile: %s", st)
		}
		if st := m.SetAttr(ctx, newFileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for strictfile: %s", st)
		}

		var smallSliceId uint64
		if st := m.NewSlice(ctx, &smallSliceId); st != 0 {
			t.Fatalf("NewSlice for small data: %s", st)
		}
		smallSlice := Slice{Id: smallSliceId, Size: 512, Len: 512}
		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		if st := m.Write(operatorCtx, newFileInode, 0, 0, smallSlice, time.Now()); st != 0 {
			t.Fatalf("Write small data: %s", st)
		}

		var largeSliceId uint64
		if st := m.NewSlice(ctx, &largeSliceId); st != 0 {
			t.Fatalf("NewSlice for large data: %s", st)
		}
		largeSlice := Slice{Id: largeSliceId, Size: 1024, Len: 1024}
		if st := m.Write(operatorCtx, newFileInode, 0, 512, largeSlice, time.Now()); st != syscall.EDQUOT {
			t.Fatalf("Write should fail with EDQUOT when exceeding file owner's quota, got: %s", st)
		}
	})

	t.Run("TruncateQuotaCheck", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1 << 20, MaxInodes: 10}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota reset user quota: %s", err)
		}
		m.getBase().loadQuotas()

		var truncFileInode Ino
		if st := m.Create(ctx, parent, "truncfile", 0644, 0, 0, &truncFileInode, &attr); st != 0 {
			t.Fatalf("Create truncfile: %s", st)
		}
		if st := m.SetAttr(ctx, truncFileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for truncfile: %s", st)
		}

		var initialSliceId uint64
		if st := m.NewSlice(ctx, &initialSliceId); st != 0 {
			t.Fatalf("NewSlice for initial data: %s", st)
		}
		initialSlice := Slice{Id: initialSliceId, Size: 512, Len: 512}
		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		if st := m.Write(operatorCtx, truncFileInode, 0, 0, initialSlice, time.Now()); st != 0 {
			t.Fatalf("Initial write to truncfile: %s", st)
		}

		fileOwnerCtx := &testContext{Context: context.Background(), uid: fileOwnerUid, gid: fileOwnerGid}
		if st := m.Truncate(fileOwnerCtx, truncFileInode, 0, 1024, &attr, false); st != 0 {
			t.Fatalf("Truncate truncfile by file owner: %s", st)
		}

		if attr.Length != 1024 {
			t.Fatalf("Truncate failed: expected length 1024, got %d", attr.Length)
		}
	})

	t.Run("MknodQuotaCheck", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1 << 20, MaxInodes: 10}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota reset user quota: %s", err)
		}
		m.getBase().loadQuotas()

		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		var deviceInode Ino
		if st := m.Mknod(operatorCtx, parent, "device", TypeFile, 0644, 0, 0, "", &deviceInode, &attr); st != 0 {
			t.Fatalf("Mknod device by operator: %s", st)
		}

		if attr.Uid != operatorUid || attr.Gid != operatorGid {
			t.Fatalf("Mknod file owner should be operator: expected uid=%d gid=%d, got uid=%d gid=%d",
				operatorUid, operatorGid, attr.Uid, attr.Gid)
		}

		m.Unlink(ctx, parent, "device")
	})

	t.Run("CloneQuotaCheck", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1 << 20, MaxInodes: 10}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota reset user quota: %s", err)
		}
		m.getBase().loadQuotas()

		var srcInode Ino
		if st := m.Create(ctx, parent, "srcfile", 0644, 0, 0, &srcInode, &attr); st != 0 {
			t.Fatalf("Create srcfile: %s", st)
		}
		if st := m.SetAttr(ctx, srcInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for srcfile: %s", st)
		}

		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		var count, total uint64
		if st := m.Clone(operatorCtx, parent, srcInode, parent, "clonefile", 0, 0, 4, &count, &total); st != 0 {
			t.Fatalf("Clone srcfile by operator: %s", st)
		}

		var cloneInode Ino
		var cloneAttr Attr
		if st := m.Lookup(ctx, parent, "clonefile", &cloneInode, &cloneAttr, false); st != 0 {
			t.Fatalf("Lookup clonefile: %s", st)
		}
		if cloneAttr.Uid != operatorUid || cloneAttr.Gid != operatorGid {
			t.Fatalf("Clone file owner should be operator: expected uid=%d gid=%d, got uid=%d gid=%d",
				operatorUid, operatorGid, cloneAttr.Uid, cloneAttr.Gid)
		}

		m.Unlink(ctx, parent, "srcfile")
		m.Unlink(ctx, parent, "clonefile")
	})

	t.Run("CrossUserOperations", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 1 << 20, MaxInodes: 10}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set file owner quota: %s", err)
		}
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", operatorUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", operatorUid): {MaxSpace: 512, MaxInodes: 2}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set operator quota: %s", err)
		}
		m.getBase().loadQuotas()

		var crossFileInode Ino
		if st := m.Create(ctx, parent, "crossfile", 0644, 0, 0, &crossFileInode, &attr); st != 0 {
			t.Fatalf("Create crossfile: %s", st)
		}
		if st := m.SetAttr(ctx, crossFileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for crossfile: %s", st)
		}

		var crossSliceId uint64
		if st := m.NewSlice(ctx, &crossSliceId); st != 0 {
			t.Fatalf("NewSlice for cross data: %s", st)
		}
		crossSlice := Slice{Id: crossSliceId, Size: 1024, Len: 1024}
		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		if st := m.Write(operatorCtx, crossFileInode, 0, 0, crossSlice, time.Now()); st != 0 {
			t.Fatalf("Write to crossfile by operator: %s", st)
		}

		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get file owner quota: %s", err)
		}
		if q := qs[fmt.Sprintf("%d", fileOwnerUid)]; q.UsedSpace < 1024 {
			t.Fatalf("File owner quota should be used: expected >= 1024, got %d", q.UsedSpace)
		}

		qs = make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", operatorUid), UserQuotaType, qs, false, false, false); err != nil {
			t.Fatalf("HandleQuota get operator quota: %s", err)
		}
		if q := qs[fmt.Sprintf("%d", operatorUid)]; q.UsedSpace > 0 {
			t.Fatalf("Operator quota should not be used for file owner's file: got %d", q.UsedSpace)
		}

		m.Unlink(ctx, parent, "crossfile")
	})

	t.Run("EdgeCases", func(t *testing.T) {
		if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", fileOwnerUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", fileOwnerUid): {MaxSpace: 0, MaxInodes: 0}}, false, false, false); err != nil {
			t.Fatalf("HandleQuota set zero quota: %s", err)
		}
		m.getBase().loadQuotas()

		var edgeFileInode Ino
		if st := m.Create(ctx, parent, "edgefile", 0644, 0, 0, &edgeFileInode, &attr); st != 0 {
			t.Fatalf("Create edgefile: %s", st)
		}
		if st := m.SetAttr(ctx, edgeFileInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: fileOwnerUid, Gid: fileOwnerGid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for edgefile: %s", st)
		}

		var edgeSliceId uint64
		if st := m.NewSlice(ctx, &edgeSliceId); st != 0 {
			t.Fatalf("NewSlice for edge data: %s", st)
		}
		edgeSlice := Slice{Id: edgeSliceId, Size: 1, Len: 1}
		operatorCtx := &testContext{Context: context.Background(), uid: operatorUid, gid: operatorGid}
		if st := m.Write(operatorCtx, edgeFileInode, 0, 0, edgeSlice, time.Now()); st != syscall.EDQUOT {
			t.Fatalf("Write should fail with EDQUOT when quota is zero, got: %s", st)
		}

		m.Unlink(ctx, parent, "edgefile")
	})

	m.Unlink(ctx, parent, "ownerfile")
	m.Unlink(ctx, parent, "strictfile")
	m.Unlink(ctx, parent, "truncfile")
}

// testContext
type testContext struct {
	context.Context
	uid uint32
	gid uint32
}

func (c *testContext) Uid() uint32                        { return c.uid }
func (c *testContext) Gid() uint32                        { return c.gid }
func (c *testContext) Gids() []uint32                     { return []uint32{c.gid} }
func (c *testContext) Pid() uint32                        { return 0 }
func (c *testContext) WithValue(k, v interface{}) Context { return c }
func (c *testContext) Cancel()                            {}
func (c *testContext) Canceled() bool                     { return false }
func (c *testContext) CheckPermission() bool              { return true }

func cleanupQuotaTest(ctx Context, m Meta, parent Ino, uid, gid uint32) {
	for i := 0; i < 3; i++ {
		filename := fmt.Sprintf("testfile%d", i)
		m.Unlink(ctx, parent, filename)
	}
	for i := 0; i < 2; i++ {
		filename := fmt.Sprintf("writefile%d", i)
		m.Unlink(ctx, parent, filename)
	}
	for i := 0; i < 4; i++ {
		filename := fmt.Sprintf("groupfile%d", i)
		m.Unlink(ctx, parent, filename)
	}

	m.Unlink(ctx, parent, "userfile")
	m.Unlink(ctx, parent, "groupfile")
	m.Unlink(ctx, parent, "hardlink")
	m.Rmdir(ctx, RootInode, "ugquota")

	m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, "/path1", DirQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, "/path2", DirQuotaType, nil, false, false, false)
	for i := 0; i < 5; i++ {
		testUid := uint32(3000 + i)
		m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", testUid), UserQuotaType, nil, false, false, false)
	}
}

func testBasicQuotaOperations(t *testing.T, m Meta, ctx Context, uid, gid uint32) {
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 1 << 30, MaxInodes: 10}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota for uid %d: %s", uid, err)
	}
	m.getBase().loadQuotas()

	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 2 << 30, MaxInodes: 20}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set group quota for gid %d: %s", gid, err)
	}
	m.getBase().loadQuotas()

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get user quota for uid %d: %s", uid, err)
	} else if q := qs[fmt.Sprintf("%d", uid)]; q.MaxSpace != 1<<30 || q.MaxInodes != 10 {
		t.Fatalf("HandleQuota get user quota for uid %d: bad result %+v", uid, q)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", gid), GroupQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get group quota for gid %d: %s", gid, err)
	} else if q := qs[fmt.Sprintf("%d", gid)]; q.MaxSpace != 2<<30 || q.MaxInodes != 20 {
		t.Fatalf("HandleQuota get group quota for gid %d: bad result %+v", gid, q)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaCheck, "", UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota check: %s", err)
	}
	if q := qs[fmt.Sprintf("uid:%d", uid)]; q == nil || q.MaxInodes != 10 {
		t.Fatalf("HandleQuota check user quota for uid %d: %+v", uid, q)
	}
	if q := qs[fmt.Sprintf("gid:%d", gid)]; q == nil || q.MaxInodes != 20 {
		t.Fatalf("HandleQuota check group quota for gid %d: %+v", gid, q)
	}

	t.Run("CheckSingleID", func(t *testing.T) {
		for _, tt := range []struct {
			qtype uint32
			id    uint32
			key   string
		}{
			{UserQuotaType, uid, fmt.Sprintf("uid:%d", uid)},
			{GroupQuotaType, gid, fmt.Sprintf("gid:%d", gid)},
		} {
			result := make(map[string]*Quota)
			require.NoError(t, m.HandleQuota(ctx, QuotaCheck, fmt.Sprint(tt.id), tt.qtype, result, false, false, false))
			require.Equal(t, map[string]*Quota{tt.key: qs[tt.key]}, result)
		}

		groupQuota := qs[fmt.Sprintf("gid:%d", gid)]
		engine := m.getBase().en
		t.Cleanup(func() {
			_, err := engine.doSetQuota(ctx, GroupQuotaType, uint64(gid), groupQuota)
			assert.NoError(t, err)
		})
		_, err := engine.doSetQuota(ctx, GroupQuotaType, uint64(gid), &Quota{
			MaxSpace: -1, MaxInodes: -1, UsedSpace: -1, UsedInodes: groupQuota.UsedInodes + 1,
		})
		require.NoError(t, err)

		require.NoError(t, m.HandleQuota(ctx, QuotaCheck, fmt.Sprint(uid), UserQuotaType, make(map[string]*Quota), false, false, false))
		require.Error(t, m.HandleQuota(ctx, QuotaCheck, fmt.Sprint(gid), GroupQuotaType, make(map[string]*Quota), false, false, false))
	})

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota list: %s", err)
	} else {
		if len(qs) < 2 {
			t.Fatalf("HandleQuota list bad result: expected at least 2, got %d", len(qs))
		}
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("HandleQuota del user quota for uid %d: %s", uid, err)
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("HandleQuota del group quota for gid %d: %s", gid, err)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota list after deletion: %s", err)
	}

	m.getBase().loadQuotas()
}

func testQuotaFileOperations(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	var userInode Ino
	var attr Attr
	if st := m.Create(ctx, parent, "userfile", 0644, 0, 0, &userInode, &attr); st != 0 {
		t.Fatalf("Create ugquota/userfile: %s", st)
	}
	if st := m.SetAttr(ctx, userInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for userfile: %s", st)
	}

	var checkAttr Attr
	if st := m.GetAttr(ctx, userInode, &checkAttr); st != 0 {
		t.Fatalf("GetAttr for userfile: %s", st)
	}
	if checkAttr.Uid != uid {
		t.Fatalf("SetAttr UID failed: expected %d, got %d", uid, checkAttr.Uid)
	}
	if checkAttr.Gid != gid {
		t.Fatalf("SetAttr GID failed: expected %d, got %d", gid, checkAttr.Gid)
	}

	var groupInode Ino
	if st := m.Create(ctx, parent, "groupfile", 0644, 0, 0, &groupInode, &attr); st != 0 {
		t.Fatalf("Create ugquota/groupfile: %s", st)
	}
	if st := m.SetAttr(ctx, groupInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for groupfile: %s", st)
	}

	m.FlushSession()
	time.Sleep(time.Second * 2)

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false); err != nil {
		t.Logf("HandleQuota delete user quota (may not exist): %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 1 << 30, MaxInodes: 10}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota for uid %d: %s", uid, err)
	}

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get user quota after file creation: %s", err)
	} else if q := qs[fmt.Sprintf("%d", uid)]; q.UsedInodes < 1 {
		t.Fatalf("HandleQuota get user quota: used inodes should be >= 1, got %d", q.UsedInodes)
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false); err != nil {
		t.Logf("HandleQuota delete group quota (may not exist): %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 2 << 30, MaxInodes: 20}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set group quota for gid %d: %s", gid, err)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get user quota after file creation: %s", err)
	} else if q := qs[fmt.Sprintf("%d", uid)]; q.UsedInodes < 1 {
		t.Fatalf("HandleQuota get user quota: used inodes should be >= 1, got %d", q.UsedInodes)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", gid), GroupQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get group quota after file creation: %s", err)
	} else if q := qs[fmt.Sprintf("%d", gid)]; q.UsedInodes < 1 {
		t.Fatalf("HandleQuota get group quota: used inodes should be >= 1, got %d", q.UsedInodes)
	}

	m.getBase().doFlushQuotas()
}

func testQuotaErrorCases(t *testing.T, m Meta, ctx Context, uid, gid uint32) {
	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, 99, "", 0, qs, false, false, false); err == nil {
		t.Fatalf("HandleQuota should fail for invalid command")
	}

	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 0, MaxInodes: 10}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota with MaxSpace=0: %s", err)
	}

	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 1 << 30, MaxInodes: 0}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set group quota with MaxInodes=0: %s", err)
	}

	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 1 << 62, MaxInodes: 1 << 30}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota with large values: %s", err)
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", 9999), UserQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("HandleQuota del non-existent user quota should not fail: %s", err)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", 9999), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get non-existent user quota should not fail: %s", err)
	}
}

func testQuotaConcurrentOperations(t *testing.T, m Meta, ctx Context) {
	var wg sync.WaitGroup

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			testUid := uint32(3000 + id)
			err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", testUid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", testUid): {MaxSpace: 1 << 20, MaxInodes: 5}}, false, false, false)
			if err != nil {
				t.Errorf("Concurrent HandleQuota set user quota for uid %d: %s", testUid, err)
			}
		}(i)
	}
	wg.Wait()

	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			testUid := uint32(3000 + id)
			qs := make(map[string]*Quota)
			err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", testUid), UserQuotaType, qs, false, false, false)
			if err != nil {
				t.Errorf("Concurrent HandleQuota get user quota for uid %d: %s", testUid, err)
			}
		}(i)
	}
	wg.Wait()
}

func testQuotaMixedTypes(t *testing.T, m Meta, ctx Context, uid, gid uint32) {
	var attr Attr

	var path1Inode Ino
	if st := m.Mkdir(ctx, RootInode, "path1", 0755, 0, 0, &path1Inode, &attr); st != 0 {
		t.Fatalf("Mkdir path1: %s", st)
	}

	var path2Inode Ino
	if st := m.Mkdir(ctx, RootInode, "path2", 0755, 0, 0, &path2Inode, &attr); st != 0 {
		t.Fatalf("Mkdir path2: %s", st)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/path1", DirQuotaType, map[string]*Quota{"/path1": {MaxSpace: 100 << 20, MaxInodes: 20}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set path quota for /path1: %s", err)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/path2", DirQuotaType, map[string]*Quota{"/path2": {MaxSpace: 200 << 20, MaxInodes: 30}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set path quota for /path2: %s", err)
	}

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota list mixed quota types: %s", err)
	}
	if len(qs) < 4 {
		t.Fatalf("HandleQuota list mixed quota types: expected at least 4, got %d", len(qs))
	}
}

func testQuotaUsageStatistics(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	var attr Attr

	for i := 0; i < 3; i++ {
		filename := fmt.Sprintf("testfile%d", i)
		var testInode Ino
		if st := m.Create(ctx, parent, filename, 0644, 0, 0, &testInode, &attr); st != 0 {
			t.Fatalf("Create %s: %s", filename, st)
		}
		if st := m.SetAttr(ctx, testInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for %s: %s", filename, st)
		}
	}

	for i := 0; i < 4; i++ {
		filename := fmt.Sprintf("groupfile%d", i)
		var groupTestInode Ino
		if st := m.Create(ctx, parent, filename, 0644, 0, 0, &groupTestInode, &attr); st != 0 {
			t.Fatalf("Create %s: %s", filename, st)
		}
		if st := m.SetAttr(ctx, groupTestInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for %s: %s", filename, st)
		}
	}

	// Set parent directory attributes to be included in quotas
	if st := m.SetAttr(ctx, parent, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for parent directory: %s", st)
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false); err != nil {
		t.Logf("HandleQuota delete user quota (may not exist): %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 1 << 30, MaxInodes: 10}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set user quota for uid %d: %s", uid, err)
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false); err != nil {
		t.Logf("HandleQuota delete group quota (may not exist): %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 2 << 30, MaxInodes: 20}}, false, false, false); err != nil {
		t.Fatalf("HandleQuota set group quota for gid %d: %s", gid, err)
	}
	m.getBase().doFlushQuotas()

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get user quota for usage verification: %s", err)
	} else if q := qs[fmt.Sprintf("%d", uid)]; q.UsedInodes < 4 {
		t.Fatalf("HandleQuota user quota usage: expected >= 4 inodes, got %d", q.UsedInodes)
	}

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", gid), GroupQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("HandleQuota get group quota for usage verification: %s", err)
	} else if q := qs[fmt.Sprintf("%d", gid)]; q.UsedInodes < 5 {
		t.Fatalf("HandleQuota group quota usage: expected >= 5 inodes, got %d", q.UsedInodes)
	}
}

func testUserGroupQuota(t *testing.T, m Meta) {
	if err := m.NewSession(true); err != nil {
		t.Fatalf("New session: %s", err)
	}
	defer m.CloseSession()
	ctx := Background()
	var parent Ino
	var attr Attr

	if st := m.Mkdir(ctx, RootInode, "ugquota", 0755, 0, 0, &parent, &attr); st != 0 {
		t.Fatalf("Mkdir ugquota: %s", st)
	}

	uid := uint32(1001)
	gid := uint32(2001)

	t.Run("BasicQuotaOperations", func(t *testing.T) {
		const name = "same-quota-id"
		var inode Ino
		var attr Attr
		if st := m.Mknod(ctx, parent, name, TypeFile, 0644, 0, 0, "", &inode, &attr); st != 0 {
			t.Fatalf("Mknod %s: %s", name, st)
		}
		t.Cleanup(func() {
			if st := m.Unlink(ctx, parent, name, true); st != 0 {
				t.Errorf("Unlink %s: %s", name, st)
			}
			m.FlushSession()
		})
		if st := m.SetAttr(ctx, inode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: uid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for %s: %s", name, st)
		}
		m.FlushSession()
		testBasicQuotaOperations(t, m, ctx, uid, uid)
	})

	t.Run("QuotaFileOperations", func(t *testing.T) {
		testQuotaFileOperations(t, m, ctx, parent, uid, gid)
	})

	t.Run("QuotaErrorCases", func(t *testing.T) {
		testQuotaErrorCases(t, m, ctx, uid, gid)
	})

	t.Run("QuotaConcurrentOperations", func(t *testing.T) {
		testQuotaConcurrentOperations(t, m, ctx)
	})

	t.Run("QuotaMixedTypes", func(t *testing.T) {
		testQuotaMixedTypes(t, m, ctx, uid, gid)
	})

	t.Run("QuotaUsageStatistics", func(t *testing.T) {
		testQuotaUsageStatistics(t, m, ctx, parent, uid, gid)
	})

	t.Run("CheckQuotaFileOwner", func(t *testing.T) {
		testCheckQuotaFileOwnerSimple(t, m)
	})

	t.Run("QuotaEdgeCases", func(t *testing.T) {
		testQuotaEdgeCases(t, m)
	})

	t.Run("HardlinkQuota", func(t *testing.T) {
		testHardlinkQuota(t, m, ctx, parent, uid, gid)
	})

	t.Run("BatchUnlinkWithUserGroupQuota", func(t *testing.T) {
		testBatchUnlinkWithUserGroupQuota(t, m, ctx, parent, uid, gid)
	})

	t.Run("SustainedInodeQuotaDecrement", func(t *testing.T) {
		testSustainedInodeQuotaDecrement(t, m, ctx, parent, uid, gid)
	})

	t.Run("SustainedInodeBeforeQuotaEnabled", func(t *testing.T) {
		testSustainedInodeBeforeQuotaEnabled(t, m, ctx, parent, uid, gid)
	})

	cleanupQuotaTest(ctx, m, parent, uid, gid)

}

func testHardlinkQuota(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set user quota: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set group quota: %s", err)
	}

	var parentPath string
	if parent == RootInode {
		parentPath = "/"
	} else {
		parentPath = "/ugquota"
	}

	if err := m.HandleQuota(ctx, QuotaSet, parentPath, DirQuotaType, map[string]*Quota{parentPath: {MaxSpace: 200 << 20, MaxInodes: 200}}, false, false, false); err != nil {
		t.Fatalf("Set directory quota for %s: %s", parentPath, err)
	}

	m.getBase().loadQuotas()

	var originalFile Ino
	var attr Attr
	fileSize := uint64(8192) // 8KB 文件
	if st := m.Create(ctx, parent, "test_original_file", 0644, 0, 0, &originalFile, &attr); st != 0 {
		t.Fatalf("Create original file: %s", st)
	}
	if st := m.SetAttr(ctx, originalFile, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for original file: %s", st)
	}

	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("NewSlice: %s", st)
	}
	slice := Slice{Id: sliceId, Size: uint32(fileSize), Len: uint32(fileSize)}
	if st := m.Write(ctx, originalFile, 0, 0, slice, time.Now()); st != 0 {
		t.Fatalf("Write data to original file: %s", st)
	}

	m.getBase().doFlushQuotas()

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after file creation: %s", err)
	}
	ugQuotaAfterFile := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterFile == nil {
		t.Fatalf("User group quota not found after file creation")
	}

	dirQs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, parentPath, DirQuotaType, dirQs, false, false, false); err != nil {
		t.Fatalf("Get directory quota after file creation: %s", err)
	}
	dirQuotaAfterFile := dirQs[parentPath]
	if dirQuotaAfterFile == nil {
		t.Fatalf("Directory quota not found after file creation")
	}

	if st := m.Link(ctx, originalFile, parent, "test_hardlink_file", &attr); st != 0 {
		t.Fatalf("Create hardlink: %s", st)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after hardlink creation: %s", err)
	}
	ugQuotaAfterHardlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterHardlink == nil {
		t.Fatalf("User group quota not found after hardlink creation")
	}

	dirQs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, parentPath, DirQuotaType, dirQs, false, false, false); err != nil {
		t.Fatalf("Get directory quota after hardlink creation: %s", err)
	}
	dirQuotaAfterHardlink := dirQs[parentPath]
	if dirQuotaAfterHardlink == nil {
		t.Fatalf("Directory quota not found after hardlink creation")
	}
	// After the new strategy, creating a hardlink does not increase user/group quota
	// because hardlink only creates a new directory entry, not a new file
	expectedSpaceIncrease := int64(0)
	expectedInodeIncrease := int64(0)

	actualSpaceIncrease := ugQuotaAfterHardlink.UsedSpace - ugQuotaAfterFile.UsedSpace
	actualInodeIncrease := ugQuotaAfterHardlink.UsedInodes - ugQuotaAfterFile.UsedInodes

	if actualSpaceIncrease != expectedSpaceIncrease {
		t.Fatalf("UG quota space increase mismatch: expected %d, got %d", expectedSpaceIncrease, actualSpaceIncrease)
	}
	if actualInodeIncrease != expectedInodeIncrease {
		t.Fatalf("UG quota inode increase mismatch: expected %d, got %d", expectedInodeIncrease, actualInodeIncrease)
	}

	dirExpectedSpaceIncrease := int64(8192)
	dirExpectedInodeIncrease := int64(1)

	dirActualSpaceIncrease := dirQuotaAfterHardlink.UsedSpace - dirQuotaAfterFile.UsedSpace
	dirActualInodeIncrease := dirQuotaAfterHardlink.UsedInodes - dirQuotaAfterFile.UsedInodes

	if dirActualSpaceIncrease != dirExpectedSpaceIncrease {
		t.Fatalf("Directory quota space increase mismatch: expected %d, got %d", dirExpectedSpaceIncrease, dirActualSpaceIncrease)
	}
	if dirActualInodeIncrease != dirExpectedInodeIncrease {
		t.Fatalf("Directory quota inode increase mismatch: expected %d, got %d", dirExpectedInodeIncrease, dirActualInodeIncrease)
	}

	if st := m.Unlink(ctx, parent, "test_hardlink_file", true); st != 0 {
		t.Fatalf("Unlink hardlink: %s", st)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after hardlink deletion: %s", err)
	}
	ugQuotaAfterUnlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterUnlink == nil {
		t.Fatalf("User group quota not found after hardlink deletion")
	}

	dirQs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, parentPath, DirQuotaType, dirQs, false, false, false); err != nil {
		t.Fatalf("Get directory quota after hardlink deletion: %s", err)
	}
	dirQuotaAfterUnlink := dirQs[parentPath]
	if dirQuotaAfterUnlink == nil {
		t.Fatalf("Directory quota not found after hardlink deletion")
	}

	// After the new strategy, deleting a hardlink does not decrease user/group quota
	// because hardlink only deletes a directory entry, not the actual file
	expectedSpaceDecrease := int64(0)
	expectedInodeDecrease := int64(0)

	actualSpaceDecrease := ugQuotaAfterHardlink.UsedSpace - ugQuotaAfterUnlink.UsedSpace
	actualInodeDecrease := ugQuotaAfterHardlink.UsedInodes - ugQuotaAfterUnlink.UsedInodes

	if actualSpaceDecrease != expectedSpaceDecrease {
		t.Fatalf("UG quota space decrease mismatch: expected %d, got %d", expectedSpaceDecrease, actualSpaceDecrease)
	}
	if actualInodeDecrease != expectedInodeDecrease {
		t.Fatalf("UG quota inode decrease mismatch: expected %d, got %d", expectedInodeDecrease, actualInodeDecrease)
	}

	dirExpectedSpaceDecrease := int64(8192)
	dirExpectedInodeDecrease := int64(1)

	dirActualSpaceDecrease := dirQuotaAfterHardlink.UsedSpace - dirQuotaAfterUnlink.UsedSpace
	dirActualInodeDecrease := dirQuotaAfterHardlink.UsedInodes - dirQuotaAfterUnlink.UsedInodes

	if dirActualSpaceDecrease != dirExpectedSpaceDecrease {
		t.Fatalf("Directory quota space decrease mismatch: expected %d, got %d", dirExpectedSpaceDecrease, dirActualSpaceDecrease)
	}
	if dirActualInodeDecrease != dirExpectedInodeDecrease {
		t.Fatalf("Directory quota inode decrease mismatch: expected %d, got %d", dirExpectedInodeDecrease, dirActualInodeDecrease)
	}

	m.Unlink(ctx, parent, "test_original_file")
	m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, parentPath, DirQuotaType, nil, false, false, false)
}

func testSustainedInodeQuotaDecrement(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	format := m.getBase().getFormat()
	format.UserGroupQuota = true
	uidKey := fmt.Sprintf("%d", uid)
	gidKey := fmt.Sprintf("%d", gid)
	if err := m.HandleQuota(ctx, QuotaSet, uidKey, UserQuotaType, map[string]*Quota{uidKey: {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set user quota: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, gidKey, GroupQuotaType, map[string]*Quota{gidKey: {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set group quota: %s", err)
	}
	m.getBase().loadQuotas()

	getUsedInodes := func(qtype uint32, key string) int64 {
		m.getBase().doFlushQuotas()
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, key, qtype, qs, false, false, false); err != nil {
			t.Fatalf("Get quota %d/%s: %s", qtype, key, err)
		}
		q := qs[key]
		if q == nil {
			t.Fatalf("quota %d/%s not found", qtype, key)
		}
		return q.UsedInodes
	}

	uidBefore := getUsedInodes(UserQuotaType, uidKey)
	gidBefore := getUsedInodes(GroupQuotaType, gidKey)

	ownerCtx := &testContext{Context: context.Background(), uid: uid, gid: gid}
	var inode Ino
	var attr Attr
	if st := m.Create(ownerCtx, parent, "sustained_inode_quota_file", 0644, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("Create sustained file: %s", st)
	}

	uidAfterCreate := getUsedInodes(UserQuotaType, uidKey)
	gidAfterCreate := getUsedInodes(GroupQuotaType, gidKey)
	if uidAfterCreate != uidBefore+1 {
		t.Fatalf("user quota inode should increase by 1 after create: before=%d after=%d", uidBefore, uidAfterCreate)
	}
	if gidAfterCreate != gidBefore+1 {
		t.Fatalf("group quota inode should increase by 1 after create: before=%d after=%d", gidBefore, gidAfterCreate)
	}

	if st := m.Unlink(ctx, parent, "sustained_inode_quota_file", true); st != 0 {
		t.Fatalf("Unlink sustained file: %s", st)
	}

	uidAfterUnlink := getUsedInodes(UserQuotaType, uidKey)
	gidAfterUnlink := getUsedInodes(GroupQuotaType, gidKey)
	if uidAfterUnlink != uidBefore+1 {
		t.Fatalf("user quota inode should remain increased after unlink (sustained): before=%d after_unlink=%d", uidBefore, uidAfterUnlink)
	}
	if gidAfterUnlink != gidBefore+1 {
		t.Fatalf("group quota inode should remain increased after unlink (sustained): before=%d after_unlink=%d", gidBefore, gidAfterUnlink)
	}

	if st := m.Close(ctx, inode); st != 0 {
		t.Fatalf("Close sustained file: %s", st)
	}

	uidAfterDelete := getUsedInodes(UserQuotaType, uidKey)
	gidAfterDelete := getUsedInodes(GroupQuotaType, gidKey)
	if uidAfterDelete != uidBefore {
		t.Fatalf("user quota inode should return to baseline after sustained delete: before=%d after=%d", uidBefore, uidAfterDelete)
	}
	if gidAfterDelete != gidBefore {
		t.Fatalf("group quota inode should return to baseline after sustained delete: before=%d after=%d", gidBefore, gidAfterDelete)
	}

	m.HandleQuota(ctx, QuotaDel, uidKey, UserQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, gidKey, GroupQuotaType, nil, false, false, false)
}

// testSustainedInodeBeforeQuotaEnabled is a regression test for #7079.
// A sustained inode created before UserGroupQuota is enabled must be counted by
// the initial scan, otherwise Close may drive usage negative.
func testSustainedInodeBeforeQuotaEnabled(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	quotaUID := uint32(3001)
	quotaGID := uint32(4001)
	uidKey := fmt.Sprintf("%d", quotaUID)
	gidKey := fmt.Sprintf("%d", quotaGID)
	const emptyFileSpace = int64(1 << 12) // align4K(0)

	format := m.getBase().getFormat()
	format.UserGroupQuota = false
	m.getBase().quotaMu.Lock()
	m.getBase().userQuotas = make(map[uint64]*Quota)
	m.getBase().groupQuotas = make(map[uint64]*Quota)
	m.getBase().quotaMu.Unlock()

	var inode Ino
	var attr Attr
	if st := m.Create(ctx, parent, "pre_quota_sustained_file", 0644, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("Create pre_quota_sustained_file: %s", st)
	}
	if st := m.SetAttr(ctx, inode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: quotaUID, Gid: quotaGID}); st != 0 {
		t.Fatalf("SetAttr pre_quota_sustained_file owner: %s", st)
	}

	if st := m.Unlink(ctx, parent, "pre_quota_sustained_file", true); st != 0 {
		t.Fatalf("Unlink pre_quota_sustained_file: %s", st)
	}

	if err := m.HandleQuota(ctx, QuotaSet, uidKey, UserQuotaType, map[string]*Quota{uidKey: {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set user quota: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, gidKey, GroupQuotaType, map[string]*Quota{gidKey: {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set group quota: %s", err)
	}
	m.getBase().loadQuotas()

	getUsage := func(qtype uint32, key string) (int64, int64) {
		m.getBase().doFlushQuotas()
		qs := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, key, qtype, qs, false, false, false); err != nil {
			t.Fatalf("Get quota %d/%s: %s", qtype, key, err)
		}
		q := qs[key]
		if q == nil {
			t.Fatalf("quota %d/%s not found", qtype, key)
		}
		return q.UsedInodes, q.UsedSpace
	}

	// Scan result should include the one sustained inode.
	if inodes, space := getUsage(UserQuotaType, uidKey); inodes != 1 || space != emptyFileSpace {
		t.Fatalf("user quota after scan should be 1 inode / %d bytes: got UsedInodes=%d UsedSpace=%d", emptyFileSpace, inodes, space)
	}
	if inodes, space := getUsage(GroupQuotaType, gidKey); inodes != 1 || space != emptyFileSpace {
		t.Fatalf("group quota after scan should be 1 inode / %d bytes: got UsedInodes=%d UsedSpace=%d", emptyFileSpace, inodes, space)
	}

	if st := m.Close(ctx, inode); st != 0 {
		t.Fatalf("Close pre_quota_sustained_file: %s", st)
	}

	if inodes, space := getUsage(UserQuotaType, uidKey); inodes != 0 || space != 0 {
		t.Fatalf("user quota after close should be empty: got UsedInodes=%d UsedSpace=%d, want 0/0", inodes, space)
	}
	if inodes, space := getUsage(GroupQuotaType, gidKey); inodes != 0 || space != 0 {
		t.Fatalf("group quota after close should be empty: got UsedInodes=%d UsedSpace=%d, want 0/0", inodes, space)
	}

	m.HandleQuota(ctx, QuotaDel, uidKey, UserQuotaType, nil, false, false, false)
	m.HandleQuota(ctx, QuotaDel, gidKey, GroupQuotaType, nil, false, false, false)
}

func testBatchUnlinkWithUserGroupQuota(t *testing.T, m Meta, ctx Context, parent Ino, uid, gid uint32) {
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", uid), UserQuotaType, map[string]*Quota{fmt.Sprintf("%d", uid): {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set user quota: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaSet, fmt.Sprintf("%d", gid), GroupQuotaType, map[string]*Quota{fmt.Sprintf("%d", gid): {MaxSpace: 100 << 20, MaxInodes: 100}}, false, false, false); err != nil {
		t.Fatalf("Set group quota: %s", err)
	}
	m.getBase().loadQuotas()

	var fileInodes []Ino
	var fileAttrs []Attr
	fileNames := []string{"batch_file1", "batch_file2", "batch_file3"}
	fileSize := uint64(4096) // 4KB per file

	for _, fileName := range fileNames {
		var inode Ino
		var attr Attr
		if st := m.Create(ctx, parent, fileName, 0644, 0, 0, &inode, &attr); st != 0 {
			t.Fatalf("Create %s: %s", fileName, st)
		}
		if st := m.SetAttr(ctx, inode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for %s: %s", fileName, st)
		}
		var sliceId uint64
		if st := m.NewSlice(ctx, &sliceId); st != 0 {
			t.Fatalf("NewSlice for %s: %s", fileName, st)
		}
		slice := Slice{Id: sliceId, Size: uint32(fileSize), Len: uint32(fileSize)}
		if st := m.Write(ctx, inode, 0, 0, slice, time.Now()); st != 0 {
			t.Fatalf("Write data to %s: %s", fileName, st)
		}
		fileInodes = append(fileInodes, inode)
		fileAttrs = append(fileAttrs, attr)
	}

	m.getBase().doFlushQuotas()

	qs := make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota before batch unlink: %s", err)
	}
	ugQuotaBefore := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaBefore == nil {
		t.Fatalf("User group quota not found before batch unlink")
	}

	var entries []*Entry
	for i, fileName := range fileNames {
		var attr Attr
		if st := m.GetAttr(ctx, fileInodes[i], &attr); st != 0 {
			t.Fatalf("GetAttr for %s: %s", fileName, st)
		}
		entries = append(entries, &Entry{
			Inode: fileInodes[i],
			Name:  []byte(fileName),
			Attr:  &attr,
		})
	}

	var count uint64
	if st := m.getBase().BatchUnlink(ctx, parent, entries, &count, false); st != 0 {
		t.Fatalf("BatchUnlink failed: %s", st)
	}

	if count != uint64(len(fileNames)) {
		t.Fatalf("BatchUnlink count mismatch: expected %d, got %d", len(fileNames), count)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after batch unlink: %s", err)
	}
	ugQuotaAfter := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfter == nil {
		t.Fatalf("User group quota not found after batch unlink")
	}

	// After the new strategy, files moved to trash do not decrease user/group quota
	// Only files permanently deleted from trash decrease quota
	expectedInodeDecrease := int64(0)
	actualInodeDecrease := ugQuotaBefore.UsedInodes - ugQuotaAfter.UsedInodes

	if actualInodeDecrease != expectedInodeDecrease {
		t.Fatalf("User group quota inode decrease mismatch: expected %d, got %d", expectedInodeDecrease, actualInodeDecrease)
	}

	expectedSpaceDecrease := int64(0)
	actualSpaceDecrease := ugQuotaBefore.UsedSpace - ugQuotaAfter.UsedSpace

	if actualSpaceDecrease != expectedSpaceDecrease {
		t.Fatalf("User group quota space decrease mismatch: expected %d, got %d", expectedSpaceDecrease, actualSpaceDecrease)
	}

	var originalInode Ino
	var originalAttr Attr
	hardlinkFileSize := uint64(8192) // 8KB
	hardlinkFileName := "hardlink_original"
	if st := m.Create(ctx, parent, hardlinkFileName, 0644, 0, 0, &originalInode, &originalAttr); st != 0 {
		t.Fatalf("Create original file for hardlink test: %s", st)
	}
	if st := m.SetAttr(ctx, originalInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for original file: %s", st)
	}
	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("NewSlice for original file: %s", st)
	}
	slice := Slice{Id: sliceId, Size: uint32(hardlinkFileSize), Len: uint32(hardlinkFileSize)}
	if st := m.Write(ctx, originalInode, 0, 0, slice, time.Now()); st != 0 {
		t.Fatalf("Write data to original file: %s", st)
	}

	hardlinkFileName2 := "hardlink_link"
	if st := m.Link(ctx, originalInode, parent, hardlinkFileName2, &originalAttr); st != 0 {
		t.Fatalf("Create hardlink: %s", st)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota before hardlink unlink: %s", err)
	}
	ugQuotaBeforeHardlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaBeforeHardlink == nil {
		t.Fatalf("User group quota not found before hardlink unlink")
	}

	var hardlinkAttr Attr
	var hardlinkInode Ino
	if st := m.Lookup(ctx, parent, hardlinkFileName2, &hardlinkInode, &hardlinkAttr, false); st != 0 {
		t.Fatalf("Lookup hardlink file: %s", st)
	}
	if hardlinkInode != originalInode {
		t.Fatalf("Hardlink inode mismatch: expected %d, got %d", originalInode, hardlinkInode)
	}
	if hardlinkAttr.Nlink < 2 {
		t.Fatalf("Expected Nlink >= 2 for hardlink, got %d", hardlinkAttr.Nlink)
	}

	var hardlinkEntry Attr
	if st := m.GetAttr(ctx, hardlinkInode, &hardlinkEntry); st != 0 {
		t.Fatalf("GetAttr for hardlink: %s", st)
	}
	hardlinkEntries := []*Entry{
		{
			Inode: hardlinkInode,
			Name:  []byte(hardlinkFileName2),
			Attr:  &hardlinkEntry,
		},
	}

	count = 0
	if st := m.getBase().BatchUnlink(ctx, parent, hardlinkEntries, &count, false); st != 0 {
		t.Fatalf("BatchUnlink hardlink failed: %s", st)
	}

	if count != 1 {
		t.Fatalf("BatchUnlink hardlink count mismatch: expected 1, got %d", count)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after hardlink unlink: %s", err)
	}
	ugQuotaAfterHardlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterHardlink == nil {
		t.Fatalf("User group quota not found after hardlink unlink")
	}

	// After the new strategy, hardlinks moved to trash do not decrease user/group quota
	expectedHardlinkInodeDecrease := int64(0)
	expectedHardlinkSpaceDecrease := int64(0)

	actualHardlinkInodeDecrease := ugQuotaBeforeHardlink.UsedInodes - ugQuotaAfterHardlink.UsedInodes
	actualHardlinkSpaceDecrease := ugQuotaBeforeHardlink.UsedSpace - ugQuotaAfterHardlink.UsedSpace

	if actualHardlinkInodeDecrease != expectedHardlinkInodeDecrease {
		t.Fatalf("Hardlink unlink: user group quota inode decrease mismatch: expected %d, got %d", expectedHardlinkInodeDecrease, actualHardlinkInodeDecrease)
	}
	if actualHardlinkSpaceDecrease != expectedHardlinkSpaceDecrease {
		t.Fatalf("Hardlink unlink: user group quota space decrease mismatch: expected %d, got %d (should be 0 for hardlink deletion)", expectedHardlinkSpaceDecrease, actualHardlinkSpaceDecrease)
	}

	var checkAttr Attr
	if st := m.GetAttr(ctx, originalInode, &checkAttr); st != 0 {
		t.Fatalf("Original file should still exist after hardlink deletion: %s", st)
	}
	if checkAttr.Nlink != hardlinkAttr.Nlink-1 {
		t.Fatalf("Original file Nlink should decrease by 1: expected %d, got %d", hardlinkAttr.Nlink-1, checkAttr.Nlink)
	}

	m.Unlink(ctx, parent, hardlinkFileName)

	// Test: Batch unlink multiple hardlinks pointing to the same inode in one call
	var multiHardlinkOriginal Ino
	var multiHardlinkOriginalAttr Attr
	multiHardlinkFileSize := uint64(12288) // 12KB
	multiHardlinkOriginalName := "multi_hardlink_original"
	if st := m.Create(ctx, parent, multiHardlinkOriginalName, 0644, 0, 0, &multiHardlinkOriginal, &multiHardlinkOriginalAttr); st != 0 {
		t.Fatalf("Create original file for multi-hardlink test: %s", st)
	}
	if st := m.SetAttr(ctx, multiHardlinkOriginal, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
		t.Fatalf("SetAttr UID and GID for multi-hardlink original file: %s", st)
	}
	var multiHardlinkSliceId uint64
	if st := m.NewSlice(ctx, &multiHardlinkSliceId); st != 0 {
		t.Fatalf("NewSlice for multi-hardlink original file: %s", st)
	}
	multiHardlinkSlice := Slice{Id: multiHardlinkSliceId, Size: uint32(multiHardlinkFileSize), Len: uint32(multiHardlinkFileSize)}
	if st := m.Write(ctx, multiHardlinkOriginal, 0, 0, multiHardlinkSlice, time.Now()); st != 0 {
		t.Fatalf("Write data to multi-hardlink original file: %s", st)
	}

	hardlinkNames := []string{"multi_hardlink1", "multi_hardlink2", "multi_hardlink3"}
	for _, linkName := range hardlinkNames {
		if st := m.Link(ctx, multiHardlinkOriginal, parent, linkName, &multiHardlinkOriginalAttr); st != 0 {
			t.Fatalf("Create hardlink %s: %s", linkName, st)
		}
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota before multi-hardlink batch unlink: %s", err)
	}
	ugQuotaBeforeMultiHardlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaBeforeMultiHardlink == nil {
		t.Fatalf("User group quota not found before multi-hardlink batch unlink")
	}

	var initialAttr Attr
	if st := m.GetAttr(ctx, multiHardlinkOriginal, &initialAttr); st != 0 {
		t.Fatalf("GetAttr for multi-hardlink original file: %s", st)
	}
	initialNlink := initialAttr.Nlink
	expectedFinalNlink := initialNlink - uint32(len(hardlinkNames))
	if initialNlink < uint32(len(hardlinkNames)+1) {
		t.Fatalf("Expected Nlink >= %d, got %d", len(hardlinkNames)+1, initialNlink)
	}

	var multiHardlinkEntries []*Entry
	for _, linkName := range hardlinkNames {
		var linkAttr Attr
		if st := m.GetAttr(ctx, multiHardlinkOriginal, &linkAttr); st != 0 {
			t.Fatalf("GetAttr for hardlink %s: %s", linkName, st)
		}
		multiHardlinkEntries = append(multiHardlinkEntries, &Entry{
			Inode: multiHardlinkOriginal,
			Name:  []byte(linkName),
			Attr:  &linkAttr,
		})
	}

	count = 0
	if st := m.getBase().BatchUnlink(ctx, parent, multiHardlinkEntries, &count, false); st != 0 {
		t.Fatalf("BatchUnlink multiple hardlinks failed: %s", st)
	}

	if count != uint64(len(hardlinkNames)) {
		t.Fatalf("BatchUnlink multiple hardlinks count mismatch: expected %d, got %d", len(hardlinkNames), count)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after multi-hardlink batch unlink: %s", err)
	}
	ugQuotaAfterMultiHardlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterMultiHardlink == nil {
		t.Fatalf("User group quota not found after multi-hardlink batch unlink")
	}

	// After the new strategy, hardlinks moved to trash do not decrease user/group quota
	expectedMultiHardlinkInodeDecrease := int64(0)
	expectedMultiHardlinkSpaceDecrease := int64(0)

	actualMultiHardlinkInodeDecrease := ugQuotaBeforeMultiHardlink.UsedInodes - ugQuotaAfterMultiHardlink.UsedInodes
	actualMultiHardlinkSpaceDecrease := ugQuotaBeforeMultiHardlink.UsedSpace - ugQuotaAfterMultiHardlink.UsedSpace

	if actualMultiHardlinkInodeDecrease != expectedMultiHardlinkInodeDecrease {
		t.Fatalf("Multi-hardlink batch unlink: user group quota inode decrease mismatch: expected %d, got %d", expectedMultiHardlinkInodeDecrease, actualMultiHardlinkInodeDecrease)
	}
	if actualMultiHardlinkSpaceDecrease != expectedMultiHardlinkSpaceDecrease {
		t.Fatalf("Multi-hardlink batch unlink: user group quota space decrease mismatch: expected %d, got %d (should be 0 for hardlink deletion)", expectedMultiHardlinkSpaceDecrease, actualMultiHardlinkSpaceDecrease)
	}

	var finalAttr Attr
	if st := m.GetAttr(ctx, multiHardlinkOriginal, &finalAttr); st != 0 {
		t.Fatalf("Original file should still exist after multi-hardlink deletion: %s", st)
	}
	if finalAttr.Nlink != expectedFinalNlink {
		t.Fatalf("Original file Nlink mismatch: expected %d, got %d (initial was %d, deleted %d links)", expectedFinalNlink, finalAttr.Nlink, initialNlink, len(hardlinkNames))
	}

	for _, linkName := range hardlinkNames {
		var lookupInode Ino
		var lookupAttr Attr
		if st := m.Lookup(ctx, parent, linkName, &lookupInode, &lookupAttr, false); st == 0 {
			t.Fatalf("Hardlink %s should have been deleted, but still exists", linkName)
		}
	}

	var originalLookupInode Ino
	var originalLookupAttr Attr
	if st := m.Lookup(ctx, parent, multiHardlinkOriginalName, &originalLookupInode, &originalLookupAttr, false); st != 0 {
		t.Fatalf("Original file %s should still exist: %s", multiHardlinkOriginalName, st)
	}
	if originalLookupInode != multiHardlinkOriginal {
		t.Fatalf("Original file inode mismatch: expected %d, got %d", multiHardlinkOriginal, originalLookupInode)
	}

	m.Unlink(ctx, parent, multiHardlinkOriginalName)

	// Test: Batch unlink symlinks
	symlinkNames := []string{"symlink1", "symlink2", "symlink3"}
	var symlinkInodes []Ino
	var symlinkAttrs []Attr
	for _, symlinkName := range symlinkNames {
		var symlinkInode Ino
		var symlinkAttr Attr
		target := "/target/" + symlinkName
		if st := m.Symlink(ctx, parent, symlinkName, target, &symlinkInode, &symlinkAttr); st != 0 {
			t.Fatalf("Create symlink %s: %s", symlinkName, st)
		}
		if st := m.SetAttr(ctx, symlinkInode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}); st != 0 {
			t.Fatalf("SetAttr UID and GID for symlink %s: %s", symlinkName, st)
		}
		symlinkInodes = append(symlinkInodes, symlinkInode)
		symlinkAttrs = append(symlinkAttrs, symlinkAttr)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota before symlink batch unlink: %s", err)
	}
	ugQuotaBeforeSymlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaBeforeSymlink == nil {
		t.Fatalf("User group quota not found before symlink batch unlink")
	}

	var symlinkEntries []*Entry
	for i, symlinkName := range symlinkNames {
		var symlinkAttr Attr
		if st := m.GetAttr(ctx, symlinkInodes[i], &symlinkAttr); st != 0 {
			t.Fatalf("GetAttr for symlink %s: %s", symlinkName, st)
		}
		symlinkEntries = append(symlinkEntries, &Entry{
			Inode: symlinkInodes[i],
			Name:  []byte(symlinkName),
			Attr:  &symlinkAttr,
		})
	}

	count = 0
	if st := m.getBase().BatchUnlink(ctx, parent, symlinkEntries, &count, false); st != 0 {
		t.Fatalf("BatchUnlink symlinks failed: %s", st)
	}

	if count != uint64(len(symlinkNames)) {
		t.Fatalf("BatchUnlink symlinks count mismatch: expected %d, got %d", len(symlinkNames), count)
	}

	m.getBase().doFlushQuotas()

	qs = make(map[string]*Quota)
	if err := m.HandleQuota(ctx, QuotaGet, fmt.Sprintf("%d", uid), UserQuotaType, qs, false, false, false); err != nil {
		t.Fatalf("Get user group quota after symlink batch unlink: %s", err)
	}
	ugQuotaAfterSymlink := qs[fmt.Sprintf("%d", uid)]
	if ugQuotaAfterSymlink == nil {
		t.Fatalf("User group quota not found after symlink batch unlink")
	}

	expectedSymlinkInodeDecrease := int64(3)
	expectedSymlinkSpaceDecrease := 3 * align4K(0)

	actualSymlinkInodeDecrease := ugQuotaBeforeSymlink.UsedInodes - ugQuotaAfterSymlink.UsedInodes
	actualSymlinkSpaceDecrease := ugQuotaBeforeSymlink.UsedSpace - ugQuotaAfterSymlink.UsedSpace

	if actualSymlinkInodeDecrease != expectedSymlinkInodeDecrease {
		t.Fatalf("Symlink batch unlink: user group quota inode decrease mismatch: expected %d, got %d", expectedSymlinkInodeDecrease, actualSymlinkInodeDecrease)
	}
	if actualSymlinkSpaceDecrease != expectedSymlinkSpaceDecrease {
		t.Fatalf("Symlink batch unlink: user group quota space decrease mismatch: expected %d, got %d (should be %d for symlink deletion)", expectedSymlinkSpaceDecrease, actualSymlinkSpaceDecrease, expectedSymlinkSpaceDecrease)
	}

	for _, symlinkName := range symlinkNames {
		var lookupInode Ino
		var lookupAttr Attr
		if st := m.Lookup(ctx, parent, symlinkName, &lookupInode, &lookupAttr, false); st == 0 {
			t.Fatalf("Symlink %s should have been deleted, but still exists", symlinkName)
		}
	}

	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", uid), UserQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("Delete user quota: %s", err)
	}
	if err := m.HandleQuota(ctx, QuotaDel, fmt.Sprintf("%d", gid), GroupQuotaType, nil, false, false, false); err != nil {
		t.Fatalf("Delete group quota: %s", err)
	}
}
