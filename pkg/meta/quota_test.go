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
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/redis/go-redis/v9"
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

func TestCheckQuota(t *testing.T) {
	const uid, gid = 1001, 2001
	operator := NewContext(0, 1002, []uint32{2002})
	for _, tc := range []struct {
		name          string
		user, group   *Quota
		space, inodes int64
		want          syscall.Errno
	}{
		{"no quota", nil, nil, 1024, 1, 0},
		{"zero limits", &Quota{}, &Quota{}, 1024, 1, 0},
		{"inodes only", &Quota{MaxInodes: 3}, &Quota{MaxInodes: 5}, 10 << 20, 0, 0},
		{"space only", &Quota{MaxSpace: 1 << 20}, &Quota{MaxSpace: 2 << 20}, 0, 100, 0},
		{"owner inodes", &Quota{MaxInodes: 3}, &Quota{MaxInodes: 5}, 0, 4, syscall.EDQUOT},
		{"owner space", &Quota{MaxSpace: 1 << 20}, &Quota{MaxSpace: 2 << 20}, 2 << 20, 1, syscall.EDQUOT},
		{"group inodes", &Quota{MaxInodes: 20}, &Quota{MaxInodes: 10}, 1024, 15, syscall.EDQUOT},
		{"mixed limits below boundary", &Quota{MaxInodes: 2}, &Quota{MaxSpace: 1 << 20}, 512 << 10, 1, 0},
		{"mixed limits at boundary", &Quota{MaxInodes: 2}, &Quota{MaxSpace: 1 << 20}, 1 << 20, 2, 0},
		{"mixed limits over user", &Quota{MaxInodes: 2}, &Quota{MaxSpace: 1 << 20}, 512 << 10, 3, syscall.EDQUOT},
		{"mixed limits over group", &Quota{MaxInodes: 2}, &Quota{MaxSpace: 1 << 20}, 2 << 20, 1, syscall.EDQUOT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &baseMeta{}
			m.setFormat(&Format{UserGroupQuota: true})
			if tc.user != nil {
				m.userQuotas = map[uint64]*Quota{uid: tc.user}
			}
			if tc.group != nil {
				m.groupQuotas = map[uint64]*Quota{gid: tc.group}
			}
			require.Equal(t, tc.want, m.checkQuota(operator, tc.space, tc.inodes, uid, gid))
		})
	}
}

func setTestQuota(t *testing.T, m Meta, qtype uint32, key string, limit Quota) {
	t.Helper()
	ctx := Background()
	require.NoError(t, m.HandleQuota(ctx, QuotaSet, key, qtype, map[string]*Quota{key: &limit}, false, false, false))
	t.Cleanup(func() {
		assert.NoError(t, m.HandleQuota(ctx, QuotaDel, key, qtype, nil, false, false, false))
	})
}

func getTestQuota(t *testing.T, m Meta, qtype uint32, key string) *Quota {
	t.Helper()
	qs := make(map[string]*Quota)
	require.NoError(t, m.HandleQuota(Background(), QuotaGet, key, qtype, qs, false, false, false))
	require.NotNil(t, qs[key], "quota %d/%s", qtype, key)
	return qs[key]
}

func checkQuotaUsage(t *testing.T, m Meta, uid, gid uint32, space, inodes int64) {
	t.Helper()
	m.getBase().doFlushQuotas()
	for _, q := range []struct {
		kind uint32
		id   uint32
	}{{UserQuotaType, uid}, {GroupQuotaType, gid}} {
		got := getTestQuota(t, m, q.kind, fmt.Sprint(q.id))
		assert.Equal(t, space, got.UsedSpace, "space for quota %d/%d", q.kind, q.id)
		assert.Equal(t, inodes, got.UsedInodes, "inodes for quota %d/%d", q.kind, q.id)
	}
}

func testUserGroupQuota(t *testing.T, m Meta) {
	require.NoError(t, m.NewSession(true))
	defer m.CloseSession()
	ctx := Background()
	const uid, gid uint32 = 10001, 20001
	uidKey, gidKey := fmt.Sprint(uid), fmt.Sprint(gid)
	owner := NewContext(0, uid, []uint32{gid})
	limit := Quota{MaxSpace: 100 << 20, MaxInodes: 100}

	// Each subtest owns its directory. In particular, Create as the owner
	// needs a writable parent and inherits its group on macOS.
	newDir := func(t *testing.T, name string) Ino {
		t.Helper()
		var dir Ino
		require.Zero(t, m.Mkdir(ctx, RootInode, name, 0755, 0, 0, &dir, nil))
		t.Cleanup(func() {
			assert.Zero(t, m.Remove(ctx, RootInode, name, true, RmrDefaultThreads, nil))
			m.FlushSession()
		})
		return dir
	}

	// Regression for #7079. The first QuotaSet must scan unlinked open
	// files that predate user/group quotas, so run this before enabling them.
	t.Run("SustainedInodeBeforeQuotaEnabled", func(t *testing.T) {
		require.False(t, m.GetFormat().UserGroupQuota)
		parent := newDir(t, "pre-quota")
		var ino Ino
		require.Zero(t, m.Create(ctx, parent, "f", 0644, 0, 0, &ino, nil))
		require.Zero(t, m.SetAttr(ctx, ino, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
		require.Zero(t, m.Unlink(ctx, parent, "f", true))

		setTestQuota(t, m, UserQuotaType, uidKey, limit)
		setTestQuota(t, m, GroupQuotaType, gidKey, limit)
		m.getBase().loadQuotas()
		checkQuotaUsage(t, m, uid, gid, align4K(0), 1)
		require.Zero(t, m.Close(ctx, ino))
		checkQuotaUsage(t, m, uid, gid, 0, 0)
	})

	t.Run("BasicQuotaOperations", func(t *testing.T) {
		parent := newDir(t, "basic-quota")
		var inode Ino
		require.Zero(t, m.Mknod(ctx, parent, "same-quota-id", TypeFile, 0644, 0, 0, "", &inode, nil))
		require.Zero(t, m.SetAttr(ctx, inode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: uid}))
		m.FlushSession()
		testBasicQuotaOperations(t, m, ctx, uid)
	})

	for _, tc := range []struct {
		name     string
		files    int
		chownDir bool
	}{
		{"QuotaFileOperations", 2, false},
		{"QuotaUsageStatistics", 7, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := newDir(t, tc.name)
			for i := 0; i < tc.files; i++ {
				var ino Ino
				require.Zero(t, m.Mknod(ctx, parent, fmt.Sprintf("file%d", i), TypeFile, 0644, 0, 0, "", &ino, nil))
				require.Zero(t, m.SetAttr(ctx, ino, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
				var attr Attr
				require.Zero(t, m.GetAttr(ctx, ino, &attr))
				require.Equal(t, uid, attr.Uid)
				require.Equal(t, gid, attr.Gid)
			}
			want := int64(tc.files)
			if tc.chownDir {
				require.Zero(t, m.SetAttr(ctx, parent, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
				want++
			}
			// Applying limits to existing files must preserve their usage.
			m.FlushSession()
			require.NoError(t, m.HandleQuota(ctx, QuotaDel, uidKey, UserQuotaType, nil, false, false, false))
			require.NoError(t, m.HandleQuota(ctx, QuotaDel, gidKey, GroupQuotaType, nil, false, false, false))
			setTestQuota(t, m, UserQuotaType, uidKey, limit)
			setTestQuota(t, m, GroupQuotaType, gidKey, limit)
			m.getBase().loadQuotas()
			checkQuotaUsage(t, m, uid, gid, want*align4K(0), want)
		})
	}

	t.Run("QuotaErrorCases", func(t *testing.T) {
		qs := make(map[string]*Quota)
		require.ErrorIs(t, m.HandleQuota(ctx, 99, "", DirQuotaType, qs, false, false, false), syscall.EINVAL)
		setTestQuota(t, m, UserQuotaType, uidKey, Quota{MaxInodes: 10})
		setTestQuota(t, m, GroupQuotaType, gidKey, Quota{MaxSpace: 1 << 30})
		large := &Quota{MaxSpace: 1 << 62, MaxInodes: 1 << 30}
		require.NoError(t, m.HandleQuota(ctx, QuotaSet, uidKey, UserQuotaType, map[string]*Quota{uidKey: large}, false, false, false))
		require.Equal(t, large.MaxSpace, getTestQuota(t, m, UserQuotaType, uidKey).MaxSpace)
		require.NoError(t, m.HandleQuota(ctx, QuotaDel, "9999", UserQuotaType, nil, false, false, false))
		require.NoError(t, m.HandleQuota(ctx, QuotaGet, "9999", UserQuotaType, qs, false, false, false))
	})

	t.Run("QuotaConcurrentOperations", func(t *testing.T) {
		// Enable quota accounting before the concurrent updates, even with -run.
		setTestQuota(t, m, UserQuotaType, uidKey, limit)
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			key := fmt.Sprint(3000 + i)
			t.Cleanup(func() {
				assert.NoError(t, m.HandleQuota(ctx, QuotaDel, key, UserQuotaType, nil, false, false, false))
			})
			wg.Go(func() {
				qs := map[string]*Quota{key: {MaxSpace: 1 << 20, MaxInodes: int64(i + 1)}}
				assert.NoError(t, m.HandleQuota(ctx, QuotaSet, key, UserQuotaType, qs, false, false, false))
			})
		}
		wg.Wait()
		for i := 0; i < 5; i++ {
			wg.Go(func() {
				key := fmt.Sprint(3000 + i)
				qs := make(map[string]*Quota)
				assert.NoError(t, m.HandleQuota(ctx, QuotaGet, key, UserQuotaType, qs, false, false, false))
				if assert.NotNil(t, qs[key]) {
					assert.Equal(t, int64(i+1), qs[key].MaxInodes)
				}
			})
		}
		wg.Wait()
	})

	t.Run("QuotaMixedTypes", func(t *testing.T) {
		newDir(t, "path1")
		newDir(t, "path2")
		want := map[string]Quota{
			"/path1":        {MaxSpace: 100 << 20, MaxInodes: 20},
			"/path2":        {MaxSpace: 200 << 20, MaxInodes: 30},
			"uid:" + uidKey: {MaxSpace: 1 << 30, MaxInodes: 10},
			"gid:" + gidKey: {MaxSpace: 2 << 30, MaxInodes: 40},
		}
		setTestQuota(t, m, DirQuotaType, "/path1", want["/path1"])
		setTestQuota(t, m, DirQuotaType, "/path2", want["/path2"])
		setTestQuota(t, m, UserQuotaType, uidKey, want["uid:"+uidKey])
		setTestQuota(t, m, GroupQuotaType, gidKey, want["gid:"+gidKey])
		qs := make(map[string]*Quota)
		require.NoError(t, m.HandleQuota(ctx, QuotaList, "", AllQuotaType, qs, false, false, false))
		for key, q := range want {
			require.NotNil(t, qs[key], "missing quota %s", key)
			assert.Equal(t, q.MaxInodes, qs[key].MaxInodes, "inodes for %s", key)
			assert.Equal(t, q.MaxSpace, qs[key].MaxSpace, "space for %s", key)
		}
	})

	t.Run("CheckQuotaFileOwner", func(t *testing.T) {
		parent := newDir(t, "owner-quota")
		operator := NewContext(0, 10002, []uint32{20002})
		setTestQuota(t, m, UserQuotaType, uidKey, Quota{MaxSpace: 8192})
		setTestQuota(t, m, GroupQuotaType, gidKey, limit)
		setTestQuota(t, m, UserQuotaType, fmt.Sprint(operator.Uid()), Quota{MaxSpace: 1})
		setTestQuota(t, m, GroupQuotaType, fmt.Sprint(operator.Gid()), Quota{MaxSpace: 1})
		m.getBase().loadQuotas()

		var ino Ino
		require.Zero(t, m.Create(ctx, parent, "f", 0666, 0, 0, &ino, nil))
		defer m.Close(ctx, ino)
		require.Zero(t, m.SetAttr(ctx, ino, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
		var id uint64
		require.Zero(t, m.NewSlice(ctx, &id))
		s := Slice{Id: id, Size: 4096, Len: 4096}
		require.Zero(t, m.Write(operator, ino, 0, 4096, s, time.Now()))
		checkQuotaUsage(t, m, uid, gid, 8192, 1)
		require.Equal(t, syscall.EDQUOT, m.Write(operator, ino, 1, 0, s, time.Now()))
		require.Zero(t, m.Truncate(operator, ino, 0, 4096, nil, false))
		checkQuotaUsage(t, m, uid, gid, 4096, 1)
		require.Zero(t, m.Truncate(operator, ino, 0, 8192, nil, false))
		require.Equal(t, syscall.EDQUOT, m.Truncate(operator, ino, 0, 8193, nil, false))
		checkQuotaUsage(t, m, uid, gid, 8192, 1)
		checkQuotaUsage(t, m, operator.Uid(), operator.Gid(), 0, 0)
	})

	t.Run("QuotaEdgeCases", func(t *testing.T) {
		operator := NewContext(0, 10002, []uint32{20002})
		setTestQuota(t, m, UserQuotaType, uidKey, Quota{MaxInodes: 2})
		base := m.getBase()
		base.loadQuotas()
		require.Zero(t, base.checkQuota(operator, 10<<20, 0, uid, gid))
		require.Equal(t, syscall.EDQUOT, base.checkQuota(operator, 0, 3, uid, gid))

		// Updating the limit must clear the old inode limit in the cache.
		qs := map[string]*Quota{uidKey: {MaxSpace: 1 << 20}}
		require.NoError(t, m.HandleQuota(ctx, QuotaSet, uidKey, UserQuotaType, qs, false, false, false))
		base.loadQuotas()
		require.Zero(t, base.checkQuota(operator, 0, 100, uid, gid))
		require.Equal(t, syscall.EDQUOT, base.checkQuota(operator, 2<<20, 0, uid, gid))
	})

	t.Run("HardlinkQuota", func(t *testing.T) {
		parent := newDir(t, "hardlink-quota")
		const path = "/hardlink-quota"
		setTestQuota(t, m, UserQuotaType, uidKey, limit)
		setTestQuota(t, m, GroupQuotaType, gidKey, limit)
		setTestQuota(t, m, DirQuotaType, path, Quota{MaxSpace: 200 << 20, MaxInodes: 200})
		m.getBase().loadQuotas()
		var ino Ino
		require.Zero(t, m.Mknod(ctx, parent, "f", TypeFile, 0644, 0, 0, "", &ino, nil))
		require.Zero(t, m.SetAttr(ctx, ino, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
		var id uint64
		require.Zero(t, m.NewSlice(ctx, &id))
		const size = 8192
		require.Zero(t, m.Write(ctx, ino, 0, 0, Slice{Id: id, Size: size, Len: size}, time.Now()))

		// Directory quotas count names, user and group quotas count inodes.
		check := func(links int64) {
			t.Helper()
			checkQuotaUsage(t, m, uid, gid, size, 1)
			q := getTestQuota(t, m, DirQuotaType, path)
			assert.Equal(t, links, q.UsedInodes)
			assert.Equal(t, links*size, q.UsedSpace)
		}
		check(1)
		require.Zero(t, m.Link(ctx, ino, parent, "link", nil))
		check(2)
		require.Zero(t, m.Unlink(ctx, parent, "link", true))
		check(1)
	})

	t.Run("BatchUnlinkWithUserGroupQuota", func(t *testing.T) {
		parent := newDir(t, "batch-unlink-quota")
		setTestQuota(t, m, UserQuotaType, uidKey, limit)
		setTestQuota(t, m, GroupQuotaType, gidKey, limit)
		m.getBase().loadQuotas()
		require.Zero(t, m.SetAttr(ctx, parent, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
		testBatchUnlinkWithUserGroupQuota(t, m, owner, parent)
	})

	t.Run("SustainedInodeQuotaDecrement", func(t *testing.T) {
		parent := newDir(t, "sustained-quota")
		setTestQuota(t, m, UserQuotaType, uidKey, limit)
		setTestQuota(t, m, GroupQuotaType, gidKey, limit)
		m.getBase().loadQuotas()
		require.Zero(t, m.SetAttr(ctx, parent, SetAttrUID|SetAttrGID, 0, &Attr{Uid: uid, Gid: gid}))
		checkQuotaUsage(t, m, uid, gid, align4K(0), 1)
		var ino Ino
		require.Zero(t, m.Create(owner, parent, "f", 0644, 0, 0, &ino, nil))
		checkQuotaUsage(t, m, uid, gid, 2*align4K(0), 2)
		require.Zero(t, m.Unlink(ctx, parent, "f", true))
		checkQuotaUsage(t, m, uid, gid, 2*align4K(0), 2)
		require.Zero(t, m.Close(ctx, ino))
		checkQuotaUsage(t, m, uid, gid, align4K(0), 1)
	})
}

func testBatchUnlinkWithUserGroupQuota(t *testing.T, m Meta, ctx Context, parent Ino) {
	// The parent itself accounts for one inode and one block.
	check := func(t *testing.T, space, inodes int64) {
		t.Helper()
		checkQuotaUsage(t, m, ctx.Uid(), ctx.Gid(), align4K(0)+space, 1+inodes)
	}
	unlink := func(t *testing.T, names []string) {
		t.Helper()
		var entries []*Entry
		for _, name := range names {
			entry := &Entry{Name: []byte(name), Attr: &Attr{}}
			require.Zero(t, m.Lookup(ctx, parent, name, &entry.Inode, entry.Attr, true))
			entries = append(entries, entry)
		}
		var count uint64
		require.Zero(t, m.BatchUnlink(ctx, parent, entries, &count, false))
		require.Equal(t, uint64(len(names)), count)
		for _, name := range names {
			var ino Ino
			require.Equal(t, syscall.ENOENT, m.Lookup(ctx, parent, name, &ino, &Attr{}, false), "lookup %s", name)
		}
	}

	t.Run("OpenFiles", func(t *testing.T) {
		names := []string{"a", "b", "c"}
		var files []Ino
		for _, name := range names {
			var ino Ino
			require.Zero(t, m.Create(ctx, parent, name, 0644, 0, 0, &ino, nil))
			var id uint64
			require.Zero(t, m.NewSlice(ctx, &id))
			require.Zero(t, m.Write(ctx, ino, 0, 0, Slice{Id: id, Size: 4096, Len: 4096}, time.Now()))
			files = append(files, ino)
		}
		check(t, 3*4096, 3)
		unlink(t, names)
		check(t, 3*4096, 3)
		for _, ino := range files {
			require.Zero(t, m.Close(ctx, ino))
		}
		check(t, 0, 0)
	})

	for _, tc := range []struct {
		name  string
		links []string
		size  uint32
	}{
		{"SingleHardlink", []string{"link"}, 8192},
		{"MultipleHardlinks", []string{"link1", "link2", "link3"}, 12288},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ino Ino
			require.Zero(t, m.Mknod(ctx, parent, "original", TypeFile, 0644, 0, 0, "", &ino, nil))
			var id uint64
			require.Zero(t, m.NewSlice(ctx, &id))
			require.Zero(t, m.Write(ctx, ino, 0, 0, Slice{Id: id, Size: tc.size, Len: tc.size}, time.Now()))
			for _, name := range tc.links {
				require.Zero(t, m.Link(ctx, ino, parent, name, nil))
			}
			var attr Attr
			require.Zero(t, m.GetAttr(ctx, ino, &attr))
			require.Equal(t, uint32(len(tc.links)+1), attr.Nlink)
			check(t, int64(tc.size), 1)
			unlink(t, tc.links)
			check(t, int64(tc.size), 1)
			var got Ino
			require.Zero(t, m.Lookup(ctx, parent, "original", &got, &attr, true))
			require.Equal(t, ino, got)
			require.Equal(t, uint32(1), attr.Nlink)
			require.Zero(t, m.Unlink(ctx, parent, "original", true))
			check(t, 0, 0)
		})
	}

	t.Run("Symlinks", func(t *testing.T) {
		names := []string{"s1", "s2", "s3"}
		for _, name := range names {
			require.Zero(t, m.Symlink(ctx, parent, name, "/target/"+name, nil, nil))
		}
		check(t, 3*align4K(0), 3)
		unlink(t, names)
		check(t, 0, 0)
	})
}

func testBasicQuotaOperations(t *testing.T, m Meta, ctx Context, id uint32) {
	key := fmt.Sprint(id)
	userKey, groupKey := "uid:"+key, "gid:"+key
	for _, tc := range []struct {
		kind  uint32
		limit Quota
	}{
		{UserQuotaType, Quota{MaxSpace: 1 << 30, MaxInodes: 10}},
		{GroupQuotaType, Quota{MaxSpace: 2 << 30, MaxInodes: 20}},
	} {
		quotas := map[string]*Quota{key: &tc.limit}
		require.NoError(t, m.HandleQuota(ctx, QuotaSet, key, tc.kind, quotas, false, false, false))
		got := getTestQuota(t, m, tc.kind, key)
		require.Equal(t, tc.limit.MaxSpace, got.MaxSpace)
		require.Equal(t, tc.limit.MaxInodes, got.MaxInodes)
	}
	m.getBase().loadQuotas()

	qs := make(map[string]*Quota)
	require.NoError(t, m.HandleQuota(ctx, QuotaCheck, "", UserQuotaType, qs, false, false, false))
	require.NotNil(t, qs[userKey])
	require.NotNil(t, qs[groupKey])
	require.Equal(t, int64(10), qs[userKey].MaxInodes)
	require.Equal(t, int64(20), qs[groupKey].MaxInodes)

	t.Run("CheckSingleID", func(t *testing.T) {
		for kind, name := range map[uint32]string{UserQuotaType: userKey, GroupQuotaType: groupKey} {
			result := make(map[string]*Quota)
			require.NoError(t, m.HandleQuota(ctx, QuotaCheck, key, kind, result, false, false, false))
			require.Equal(t, map[string]*Quota{name: qs[name]}, result)
		}

		// Corrupt only the group usage. A user check for the same ID must still succeed.
		groupQuota := qs[groupKey]
		engine := m.getBase().en
		t.Cleanup(func() {
			_, err := engine.doSetQuota(ctx, GroupQuotaType, uint64(id), groupQuota)
			assert.NoError(t, err)
		})
		_, err := engine.doSetQuota(ctx, GroupQuotaType, uint64(id), &Quota{
			MaxSpace: -1, MaxInodes: -1, UsedSpace: -1, UsedInodes: groupQuota.UsedInodes + 1,
		})
		require.NoError(t, err)
		require.NoError(t, m.HandleQuota(ctx, QuotaCheck, key, UserQuotaType, make(map[string]*Quota), false, false, false))
		require.Error(t, m.HandleQuota(ctx, QuotaCheck, key, GroupQuotaType, make(map[string]*Quota), false, false, false))
	})

	listed := make(map[string]*Quota)
	require.NoError(t, m.HandleQuota(ctx, QuotaList, "", AllQuotaType, listed, false, false, false))
	require.Contains(t, listed, userKey)
	require.Contains(t, listed, groupKey)
	for _, kind := range []uint32{UserQuotaType, GroupQuotaType} {
		require.NoError(t, m.HandleQuota(ctx, QuotaDel, key, kind, nil, false, false, false))
	}
	clear(listed)
	require.NoError(t, m.HandleQuota(ctx, QuotaList, "", AllQuotaType, listed, false, false, false))
	require.NotContains(t, listed, userKey)
	require.NotContains(t, listed, groupKey)
	m.getBase().loadQuotas()
}

func testQuotaFeatureEnable(t *testing.T, m Meta) {
	for _, qtype := range []uint32{DirQuotaType, UserQuotaType, GroupQuotaType} {
		t.Run(fmt.Sprint(qtype), func(t *testing.T) {
			format := testFormat()
			format.DirStats = false
			format.Bucket = "before-quota-enable"
			format.Tiers = object.NewTiers("standard")
			if err := m.Init(format, false); err != nil {
				t.Fatal(err)
			}
			stale := m.getBase().getFormat().Clone()
			latest := stale.Clone()
			latest.Bucket = "updated-before-reload"
			latest.DirStats = qtype != DirQuotaType
			latest.UserGroupQuota = qtype == DirQuotaType
			if err := m.Init(latest, false); err != nil {
				t.Fatal(err)
			}
			// Simulate a client's published configuration before its next heartbeat.
			m.getBase().setFormat(stale)
			var reloadedBucket atomic.Value
			m.OnReload(func(format *Format) error {
				reloadedBucket.Store(format.Bucket)
				return nil
			})
			key := "12345"
			if qtype == DirQuotaType {
				key = "/"
			}
			for range 2 {
				if err := m.HandleQuota(Background(), QuotaSet, key, qtype,
					map[string]*Quota{key: {MaxSpace: 1 << 30, MaxInodes: 10}}, false, false, false); err != nil {
					t.Fatal(err)
				}
				stored, err := m.getBase().loadFormat(false)
				if err != nil {
					t.Fatal(err)
				}
				if stored.Bucket != latest.Bucket || !stored.DirStats || !stored.UserGroupQuota {
					t.Fatalf("quota enable overwrote stored configuration: %s", stored)
				}
				quotas := make(map[string]*Quota)
				if err := m.HandleQuota(Background(), QuotaGet, key, qtype, quotas, false, false, false); err != nil {
					t.Fatal(err)
				}
				if q := quotas[key]; q == nil || q.MaxSpace != 1<<30 || q.MaxInodes != 10 {
					t.Fatalf("quota limits changed: %+v", q)
				}
				m.getBase().reloadFormat()
				if got := reloadedBucket.Load(); got != latest.Bucket {
					t.Fatalf("quota enable hid a storage change from reload callbacks: %v", got)
				}
				m.getBase().setFormat(stale)
			}
			if err := m.Reset(); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("Concurrent", func(t *testing.T) {
		format := testFormat()
		format.DirStats = false
		if err := m.Init(format, false); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, qtype := range []uint32{DirQuotaType, UserQuotaType} {
			go func() {
				<-start
				_, _, err := m.getBase().en.doEnableQuota(Background(), qtype)
				results <- err
			}()
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		stored, err := m.getBase().loadFormat(false)
		if err != nil || !stored.DirStats || !stored.UserGroupQuota {
			t.Fatalf("concurrent feature lost: %v, %v", stored, err)
		}
		if err := m.Reset(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Canceled", func(t *testing.T) {
		format := testFormat()
		format.DirStats = false
		if err := m.Init(format, false); err != nil {
			t.Fatal(err)
		}
		before, err := m.getBase().en.doLoad()
		if err != nil {
			t.Fatal(err)
		}
		ctx := NewContext(1, 0, []uint32{0})
		ctx.Cancel()
		if _, err := m.getBase().enableQuota(ctx, DirQuotaType); err == nil {
			t.Fatal("canceled feature update succeeded")
		}
		after, err := m.getBase().en.doLoad()
		if err != nil || !bytes.Equal(before, after) || m.getBase().getFormat().DirStats {
			t.Fatalf("failed update changed persisted or published format: %s, %v", after, err)
		}
	})
	if r, ok := m.(*redisMeta); ok {
		t.Run("ChangeLogErrors", func(t *testing.T) {
			testQuotaEnableChangeLogErrors(t, r)
		})
	}
}

func TestQuotaEnableFormat(t *testing.T) {
	expected := &Format{Name: "test", UUID: "volume-id"}
	body := []byte(`{"Name":"test","UUID":"volume-id","Bucket":"current","future_setting":{"value":123}}`)
	for _, qtype := range []uint32{DirQuotaType, UserQuotaType, GroupQuotaType} {
		format, data, err := quotaEnableFormat(body, expected, qtype)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]json.RawMessage
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		if string(document["future_setting"]) != `{"value":123}` || format.Bucket != "current" {
			t.Fatalf("unrelated settings changed: %s", data)
		}
		if qtype == DirQuotaType && !format.DirStats || qtype != DirQuotaType && !format.UserGroupQuota {
			t.Fatalf("requested feature was not enabled: %s", format)
		}
		if _, again, err := quotaEnableFormat(data, expected, qtype); err != nil || again != nil {
			t.Fatalf("repeated enable should not rewrite format: %s, %v", again, err)
		}
		alias := "usergroupquota"
		if qtype == DirQuotaType {
			alias = "dirstats"
		}
		mixedCase := []byte(fmt.Sprintf(`{"Name":"test","UUID":"volume-id",%q:false}`, alias))
		_, data, err = quotaEnableFormat(mixedCase, expected, qtype)
		var loaded Format
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &loaded); err != nil {
			t.Fatal(err)
		}
		if qtype == DirQuotaType && !loaded.DirStats || qtype != DirQuotaType && !loaded.UserGroupQuota {
			t.Fatalf("existing case-insensitive setting overrode feature: %s", data)
		}
	}
	for _, invalid := range [][]byte{nil, []byte(`null`), []byte(`{`), []byte(`{"Name":"other","UUID":"volume-id"}`), []byte(`{"Name":"test","UUID":"other-volume"}`)} {
		if _, data, err := quotaEnableFormat(invalid, expected, DirQuotaType); err == nil || data != nil {
			t.Fatalf("invalid or replaced volume accepted: %q, %s, %v", invalid, data, err)
		}
	}
	if _, _, err := quotaEnableFormat(body, expected, AllQuotaType); err == nil {
		t.Fatal("invalid feature type accepted")
	}
	future := []byte(fmt.Sprintf(`{"Name":"test","UUID":"volume-id","MetaVersion":%d}`, MaxVersion+1))
	if _, data, err := quotaEnableFormat(future, expected, DirQuotaType); err == nil || data != nil {
		t.Fatal("unsupported metadata version accepted")
	}
}

func testQuotaEnableChangeLogErrors(t *testing.T, r *redisMeta) {
	ctx := Background()
	for _, qtype := range []uint32{DirQuotaType, UserQuotaType, GroupQuotaType} {
		t.Run(fmt.Sprint(qtype), func(t *testing.T) {
			for _, failure := range []string{"log-type", "counter-type", "counter-invalid", "counter-overflow"} {
				t.Run(failure, func(t *testing.T) {
					if err := r.Reset(); err != nil {
						t.Fatal(err)
					}
					f := testFormat()
					f.DirStats = false
					f.UserGroupQuota = false
					f.ChangeLog = true
					if err := r.Init(f, false); err != nil {
						t.Fatal(err)
					}
					keys := []string{r.dirUsedSpaceKey(), r.dirUsedInodesKey(), r.userQuotaKey(), r.userQuotaUsedSpaceKey(), r.userQuotaUsedInodesKey(), r.groupQuotaKey(), r.groupQuotaUsedSpaceKey(), r.groupQuotaUsedInodesKey()}
					for _, key := range keys {
						if err := r.rdb.HSet(ctx, key, "1", "4096").Err(); err != nil {
							t.Fatal(err)
						}
					}
					switch failure {
					case "log-type":
						if err := r.rdb.Set(ctx, r.txnLogKey(), "wrong type", 0).Err(); err != nil {
							t.Fatal(err)
						}
					case "counter-type":
						if err := r.rdb.RPush(ctx, r.txnLastLog(), "wrong type").Err(); err != nil {
							t.Fatal(err)
						}
					case "counter-invalid":
						if err := r.rdb.Set(ctx, r.txnLastLog(), "not-an-integer", 0).Err(); err != nil {
							t.Fatal(err)
						}
					case "counter-overflow":
						if err := r.rdb.Set(ctx, r.txnLastLog(), "9223372036854775807", 0).Err(); err != nil {
							t.Fatal(err)
						}
					}
					keys = append(keys, r.setting(), r.txnLogKey(), r.txnLastLog())
					before := make(map[string][]byte)
					for _, key := range keys {
						value, err := r.rdb.Dump(ctx, key).Bytes()
						if err != nil && err != redis.Nil {
							t.Fatal(err)
						}
						before[key] = value
					}
					_, err := r.enableQuota(ctx, qtype)
					if err == nil {
						t.Error("invalid change-log input accepted")
					}
					for _, key := range keys {
						after, e := r.rdb.Dump(ctx, key).Bytes()
						if e != nil && e != redis.Nil {
							t.Fatal(e)
						}
						if !bytes.Equal(before[key], after) {
							t.Errorf("failed quota enable mutated key %q", key)
						}
					}
					if r.getFormat().DirStats || r.getFormat().UserGroupQuota {
						t.Error("failed enable published feature")
					}
				})
			}
		})
	}
}
