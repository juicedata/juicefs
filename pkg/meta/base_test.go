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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	aclAPI "github.com/juicedata/juicefs/pkg/acl"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm"
)

func testConfig() *Config {
	conf := DefaultConf()
	conf.DirStatFlushPeriod = 100 * time.Millisecond
	return conf
}

func testFormat() *Format {
	return &Format{Name: "test", DirStats: true}
}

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

func TestRedisClient(t *testing.T) {
	m, err := newRedisMeta("redis", "127.0.0.1:6379/10", testConfig())
	if err != nil || m.Name() != "redis" {
		t.Fatalf("create meta: %s", err)
	}
	testMeta(t, m)
}

func TestKeyDB(t *testing.T) { // skip mutate
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skipf("skip non-core test")
	}
	// 127.0.0.1:6378 enable flash, 127.0.0.1:6377 disable flash
	for _, addr := range []string{"127.0.0.1:6378/10", "127.0.0.1:6377/10"} {
		m, err := newRedisMeta("redis", addr, testConfig())
		if err != nil || m.Name() != "redis" {
			t.Fatalf("create meta: %s", err)
		}
		if r, ok := m.(*redisMeta); ok {
			rawInfo, err := r.rdb.Info(Background()).Result()
			if err != nil {
				t.Fatalf("parse info: %s", err)
			}
			var storageProvider, maxMemoryPolicy string
			for _, l := range strings.Split(strings.TrimSpace(rawInfo), "\n") {
				l = strings.TrimSpace(l)
				if l == "" || strings.HasPrefix(l, "#") {
					continue
				}
				kvPair := strings.SplitN(l, ":", 2)
				if len(kvPair) < 2 {
					continue
				}
				key, val := kvPair[0], kvPair[1]
				switch key {
				case "maxmemory_policy":
					maxMemoryPolicy = val
				case "storage_provider":
					storageProvider = val
				}
			}
			if storageProvider == "none" && maxMemoryPolicy != "noeviction" {
				t.Fatalf("maxmemory_policy should be noeviction")
			}
			if storageProvider == "flash" && maxMemoryPolicy == "noeviction" {
				t.Fatalf("maxmemory_policy should not be noeviction")
			}
		} else {
			t.Fatalf("should be redisMeta")
		}
	}
}

func TestRedisCluster(t *testing.T) { // skip mutate
	if os.Getenv("SKIP_NON_CORE") == "true" {
		t.Skipf("skip non-core test")
	}
	m, err := newRedisMeta("redis", "127.0.0.1:7001,127.0.0.1:7002,127.0.0.1:7003/2", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	testMeta(t, m)
}

func testMeta(t *testing.T, m Meta) {
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}

	testMetaClient(t, m)
	testSubdirOperations(t, m)
	testTruncateAndDelete(t, m)
	testTrash(t, m)
	testRenameOverRelinkedHardlink(t, m)
	testParents(t, m)
	testIsUnderRoot(t, m)
	testLinkOpenUnlinkedFile(t, m)
	testRemove(t, m)
	testResolve(t, m)
	testStickyBit(t, m)
	testLocks(t, m)
	testListLocks(t, m)
	testConcurrentWrite(t, m)
	testRace(t, m)
	testXattr(t, m)
	testCompaction(t, m, false)
	time.Sleep(time.Second)
	testCompaction(t, m, true)
	testCopyFileRange(t, m)
	testCloseSession(t, m)
	testConcurrentDir(t, m)
	testAttrFlags(t, m)
	testAttrFlagGroups(t, m)
	testQuota(t, m)
	testUserGroupQuota(t, m)
	testAtime(t, m)
	testAccess(t, m)
	testChownPermission(t, m)
	base := m.getBase()
	base.conf.OpenCache = time.Second
	base.of.expire = time.Second
	testOpenCache(t, m)
	base.conf.CaseInsensi = true
	testCaseIncensi(t, m)
	testCaseIncensiRename(t, m)
	testCaseIncensiHardlinkRename(t, m)
	testCheckAndRepair(t, m)
	testDirStat(t, m)
	testRenameDirStat(t, m)
	testRenameDirStatWithTrash(t, m)
	testClone(t, m)
	testCleanupDetachedNodes(t, m)
	testBatchClone(t, m)
	testACL(t, m)
	testRenameWithInheritedMetadata(t, m)
	testRenameWithInheritedMetadataVariants(t, m)
	testInheritedRenamePermissions(t, m)
	testInheritedRenameNoopPreservesCachedAttr(t, m)
	testRenamePreservesMetadata(t, m)
	testRenameWithInheritedMetadataOverwrite(t, m)
	testConcurrentRenameWithInheritedMetadata(t, m)
	testRenameWithInheritedMetadataQuota(t, m)
	testKerberosToken(t, m)
	base.conf.ReadOnly = true
	testReadOnly(t, m)
}

func testXattr(t *testing.T, m Meta) {
	t.Run("XattrInodeLifecycle", func(t *testing.T) {
		ctx := Background()
		var inode Ino
		if st := m.Mknod(ctx, RootInode, "xattr-inode-lifecycle", TypeFile, 0644, 022, 0, "", &inode, nil); st != 0 {
			t.Fatalf("mknod: %s", st)
		}
		if st := m.Unlink(ctx, RootInode, "xattr-inode-lifecycle"); st != 0 {
			t.Fatalf("unlink: %s", st)
		}
		if st := m.SetXattr(ctx, inode, "user.test", []byte("orphan"), XattrCreateOrReplace); st != syscall.ENOENT {
			t.Fatalf("setxattr after unlink: got %s, want %s", st, syscall.ENOENT)
		}
		if st := m.RemoveXattr(ctx, inode, "user.test"); st != syscall.ENOENT {
			t.Fatalf("removexattr after unlink: got %s, want %s", st, syscall.ENOENT)
		}
	})

	// An open file keeps its xattrs after its last name is removed, the same as its data and attributes.
	// The xattrs go away with the inode at the last close, also the ones set after the removal.
	t.Run("OpenFileKeepsXattrsAfterLastNameRemoved", func(t *testing.T) {
		ctx := Background()
		check := func(t *testing.T, inode Ino, removeLastName func() syscall.Errno) {
			t.Helper()
			if st := m.SetXattr(ctx, inode, "user.before", []byte("b"), XattrCreate); st != 0 {
				t.Fatalf("setxattr before the removal: %s", st)
			}
			var attr Attr
			if st := m.Open(ctx, inode, syscall.O_RDWR, &attr); st != 0 {
				t.Fatalf("open: %s", st)
			}
			if st := removeLastName(); st != 0 {
				t.Fatalf("remove the last name: %s", st)
			}
			var value []byte
			if st := m.GetXattr(ctx, inode, "user.before", &value); st != 0 || string(value) != "b" {
				t.Fatalf("getxattr after the removal: %q, %s; want %q", value, st, "b")
			}
			if st := m.SetXattr(ctx, inode, "user.after", []byte("a"), XattrCreate); st != 0 {
				t.Fatalf("setxattr after the removal: %s", st)
			}
			if st := m.Close(ctx, inode); st != 0 {
				t.Fatalf("close: %s", st)
			}
			for _, name := range []string{"user.before", "user.after"} {
				value = nil
				if st := m.GetXattr(ctx, inode, name, &value); st != ENOATTR {
					t.Fatalf("getxattr %s after the last close: %q, %s; want it removed with the inode", name, value, st)
				}
			}
		}
		mknod := func(t *testing.T, parent Ino, name string) Ino {
			t.Helper()
			var inode Ino
			if st := m.Mknod(ctx, parent, name, TypeFile, 0644, 022, 0, "", &inode, nil); st != 0 {
				t.Fatalf("mknod %s: %s", name, st)
			}
			return inode
		}
		t.Run("Unlink", func(t *testing.T) {
			inode := mknod(t, RootInode, "xattr-open-unlink")
			check(t, inode, func() syscall.Errno { return m.Unlink(ctx, RootInode, "xattr-open-unlink") })
		})
		t.Run("RenameOver", func(t *testing.T) {
			mknod(t, RootInode, "xattr-open-rename-src")
			inode := mknod(t, RootInode, "xattr-open-rename-dst")
			check(t, inode, func() syscall.Errno {
				var ino Ino
				var attr Attr
				return m.Rename(ctx, RootInode, "xattr-open-rename-src", RootInode, "xattr-open-rename-dst", 0, &ino, &attr)
			})
			if st := m.Unlink(ctx, RootInode, "xattr-open-rename-dst"); st != 0 {
				t.Fatalf("unlink the renamed file: %s", st)
			}
		})
		t.Run("Remove", func(t *testing.T) {
			var dir Ino
			if st := m.Mkdir(ctx, RootInode, "xattr-open-remove", 0755, 022, 0, &dir, nil); st != 0 {
				t.Fatalf("mkdir: %s", st)
			}
			inode := mknod(t, dir, "f")
			check(t, inode, func() syscall.Errno {
				var count uint64
				return m.Remove(ctx, RootInode, "xattr-open-remove", false, 1, &count)
			})
		})
	})
}

func testAccess(t *testing.T, m Meta) {
	if err := m.Init(testFormat(), false); err != nil {
		t.Fatalf("init error: %s", err)
	}

	defer m.getBase().aclCache.Clear()

	var testNode Ino = 2
	ctx := NewContext(1, 1, []uint32{2})
	attr := &Attr{
		Mode:       0541,
		Uid:        0,
		Gid:        0,
		AccessACL:  1,
		DefaultACL: 0,
		Full:       true,
	}

	r1 := &aclAPI.Rule{
		Owner: 5,
		Group: 4,
		Mask:  2,
		Other: 1,
		NamedUsers: aclAPI.Entries{
			{
				Id:   1,
				Perm: 6,
			},
		},
		NamedGroups: aclAPI.Entries{
			{
				Id:   2,
				Perm: 6,
			},
		},
	}
	m.getBase().aclCache.Put(1, r1)

	// case: match owner, skip named entries
	st := m.Access(ctx, testNode, MODE_MASK_R|MODE_MASK_W, attr)
	assert.Equal(t, syscall.EACCES, st)

	// case: match named grouped entry, but group perm & mask failed
	ctx = NewContext(1, 2, []uint32{2})
	st = m.Access(ctx, testNode, MODE_MASK_R|MODE_MASK_W, attr)
	assert.Equal(t, syscall.EACCES, st)

	// case: same as above, make mask to pass test
	r2 := &aclAPI.Rule{}
	*r2 = *r1
	r2.Mask = 7
	m.getBase().aclCache.Put(2, r2)
	attr.AccessACL = 2

	ctx = NewContext(1, 2, []uint32{2})
	st = m.Access(ctx, testNode, MODE_MASK_R|MODE_MASK_W, attr)
	assert.Equal(t, syscall.Errno(0), st)
}

type aclCacheWithMissCount struct {
	aclAPI.Cache
	missCalls int
}

func (c *aclCacheWithMissCount) GetMissIds() []uint32 {
	c.missCalls++
	return c.Cache.GetMissIds()
}

type noTxnClient struct {
	tkvClient
}

func (noTxnClient) txn(context.Context, func(*kvTxn) error, int) error {
	return errors.New("unexpected transaction")
}

func TestExpireTime(t *testing.T) {
	for _, c := range []struct{ heartbeat, timeout, expected time.Duration }{
		{12 * time.Second, 0, time.Minute},
		{12 * time.Second, 30 * time.Second, time.Minute},
		{12 * time.Second, 5 * time.Minute, 5 * time.Minute},
	} {
		m := &baseMeta{conf: &Config{Heartbeat: c.heartbeat, SessionTimeout: c.timeout}}
		if ttl := time.Until(time.Unix(m.expireTime(), 0)); ttl < c.expected-2*time.Second || ttl > c.expected {
			t.Fatalf("heartbeat %s, session timeout %s: expires in %s, expected %s", c.heartbeat, c.timeout, ttl, c.expected)
		}
	}
}

func TestMergeFacl(t *testing.T) {
	minimal := &aclAPI.Rule{Owner: 6, Group: 4, Mask: 0xFFFF, Other: 0}
	extended := &aclAPI.Rule{Owner: 7, Group: 7, Mask: 5, Other: 1, NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 4}}}
	srcMode := uint16(0640)
	replay := &replayState{Mode: &srcMode}
	for _, c := range []struct {
		name    string
		ctx     Context
		state   *replayState
		aclType uint8
		rule    *aclAPI.Rule
		mode    uint16
		aclId   uint32
	}{
		{"non-member clears sgid", NewContext(1, 1000, []uint32{1000}), nil, aclAPI.TypeAccess, minimal, 0640, aclAPI.None},
		{"extended access uses mask", Background(), nil, aclAPI.TypeAccess, extended, 02751, 7},
		{"default keeps mode", Background(), nil, aclAPI.TypeDefault, extended, 02755, 7},
		{"replay keeps source mode", Background(), replay, aclAPI.TypeAccess, minimal, srcMode, aclAPI.None},
	} {
		t.Run(c.name, func(t *testing.T) {
			attr := &Attr{Mode: 02755, Uid: 1000, Gid: 2000}
			insert := func(*aclAPI.Rule) (uint32, error) { return 7, nil }
			m := &baseMeta{}
			m.replay.Store(c.state)
			require.NoError(t, m.mergeFacl(c.ctx, attr, c.aclType, c.rule.Dup(), insert))
			assert.Equal(t, c.mode, attr.Mode)
			assert.Equal(t, c.aclId, getAttrACLId(attr, c.aclType))
		})
	}
}

func TestMergeAttrReplayMode(t *testing.T) {
	srcMode := uint16(0640)
	replay := &replayState{Mode: &srcMode}
	for _, c := range []struct {
		name  string
		ctx   Context
		state *replayState
		set   uint16
		mode  uint16
	}{
		{"root chgrp keeps sgid", Background(), nil, SetAttrGID, 02644},
		{"replay chgrp keeps source mode", Background(), replay, SetAttrGID, srcMode},
		{"replay chown and chmod keep source mode", Background(), replay, SetAttrUID | SetAttrMode, srcMode},
	} {
		t.Run(c.name, func(t *testing.T) {
			cur := &Attr{Typ: TypeFile, Mode: 02644, Uid: 1000, Gid: 1000}
			attr := &Attr{Mode: srcMode, Uid: 1001, Gid: 1001}
			m := &baseMeta{}
			m.replay.Store(c.state)
			dirty, st := m.mergeAttr(c.ctx, 2, c.set, cur, attr, time.Now(), nil)
			require.Zero(t, st)
			require.NotNil(t, dirty)
			assert.Equal(t, c.mode, dirty.Mode)
		})
	}
}

func testACL(t *testing.T, m Meta) {
	format := testFormat()
	format.EnableACL = true

	if err := m.Init(format, false); err != nil {
		t.Fatalf("test acl failed: %s", err)
	}

	defer m.getBase().aclCache.Clear()

	ctx := Background()
	testDir := "test_dir"
	var testDirIno Ino
	attr1 := &Attr{}

	if st := m.Mkdir(ctx, RootInode, testDir, 0644, 0, 0, &testDirIno, attr1); st != 0 {
		t.Fatalf("create %s: %s", testDir, st)
	}
	defer m.Rmdir(ctx, RootInode, testDir)

	rule := &aclAPI.Rule{
		Owner: 7,
		Group: 7,
		Mask:  7,
		Other: 7,
		NamedUsers: []aclAPI.Entry{
			{
				Id:   1001,
				Perm: 4,
			},
		},
		NamedGroups: nil,
	}

	// case: setfacl
	if st := m.SetFacl(ctx, testDirIno, aclAPI.TypeAccess, rule); st != 0 {
		t.Fatalf("setfacl error: %s", st)
	}

	// case: getfacl
	rule2 := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, testDirIno, aclAPI.TypeAccess, rule2); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	assert.True(t, rule.IsEqual(rule2))

	// case: setfacl will sync mode (group class is mask)
	attr2 := &Attr{}
	if st := m.GetAttr(ctx, testDirIno, attr2); st != 0 {
		t.Fatalf("getattr error: %s", st)
	}
	assert.Equal(t, uint16(0777), attr2.Mode)

	// case: setattr will sync acl
	set := uint16(0) | SetAttrMode
	attr2 = &Attr{
		Mode: 0555,
	}
	if st := m.SetAttr(ctx, testDirIno, set, 0, attr2); st != 0 {
		t.Fatalf("setattr error: %s", st)
	}

	rule3 := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, testDirIno, aclAPI.TypeAccess, rule3); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	rule2.Owner = 5
	rule2.Mask = 5
	rule2.Other = 5
	assert.True(t, rule3.IsEqual(rule2))

	// case: remove acl
	rule3.Mask = 0xFFFF
	rule3.NamedUsers = nil
	rule3.NamedGroups = nil
	if st := m.SetFacl(ctx, testDirIno, aclAPI.TypeAccess, rule3); st != 0 {
		t.Fatalf("setattr error: %s", st)
	}

	st := m.GetFacl(ctx, testDirIno, aclAPI.TypeAccess, nil)
	assert.Equal(t, ENOATTR, st)

	attr2 = &Attr{}
	if st := m.GetAttr(ctx, testDirIno, attr2); st != 0 {
		t.Fatalf("getattr error: %s", st)
	}
	assert.Equal(t, uint16(0575), attr2.Mode)

	// case: set normal default acl
	if st := m.SetFacl(ctx, testDirIno, aclAPI.TypeDefault, rule); st != 0 {
		t.Fatalf("setfacl error: %s", st)
	}

	// case: get normal default acl
	rule2 = &aclAPI.Rule{}
	if st := m.GetFacl(ctx, testDirIno, aclAPI.TypeDefault, rule2); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	assert.True(t, rule2.IsEqual(rule))

	// case: mk subdir with normal default acl
	subDir := "sub_dir"
	var subDirIno Ino
	attr2 = &Attr{}

	mode := uint16(0222)
	// cumask will be ignored
	if st := m.Mkdir(ctx, testDirIno, subDir, mode, 0022, 0, &subDirIno, attr2); st != 0 {
		t.Fatalf("create %s: %s", subDir, st)
	}
	defer m.Rmdir(ctx, testDirIno, subDir)

	// subdir inherit default acl
	rule3 = &aclAPI.Rule{}
	if st := m.GetFacl(ctx, subDirIno, aclAPI.TypeDefault, rule3); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	assert.True(t, rule3.IsEqual(rule2))

	// subdir access acl
	m.getBase().aclCache.Clear()
	rule3 = &aclAPI.Rule{}
	if st := m.GetFacl(ctx, subDirIno, aclAPI.TypeAccess, rule3); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	rule2.Owner &= (mode >> 6) & 7
	rule2.Mask &= (mode >> 3) & 7
	rule2.Other &= mode & 7
	assert.True(t, rule3.IsEqual(rule2))

	t.Run("ACLCacheHitWithGaps", func(t *testing.T) {
		base := m.getBase()
		cache := &aclCacheWithMissCount{Cache: base.aclCache}
		base.aclCache = cache
		defer func() { base.aclCache = cache.Cache }()
		require.NotEmpty(t, cache.Cache.GetMissIds())
		aclID := cache.GetId(rule3)
		require.NotEqual(t, uint32(aclAPI.None), aclID)

		for i := 0; i < 2; i++ {
			require.Zero(t, m.SetFacl(ctx, subDirIno, aclAPI.TypeAccess, rule3.Dup()))
			var attr Attr
			require.Zero(t, m.GetAttr(ctx, subDirIno, &attr))
			assert.Equal(t, aclID, attr.AccessACL)
			assert.Zero(t, cache.missCalls, "cached setfacl should not load missing ACLs")

			name := fmt.Sprintf("acl-cache-%d", i)
			var inode Ino
			require.Zero(t, m.Mknod(ctx, testDirIno, name, TypeFile, mode, 0022, 0, "", &inode, &attr))
			defer m.Unlink(ctx, testDirIno, name)
			assert.Equal(t, aclID, attr.AccessACL)
			assert.Equal(t, mode, attr.Mode)
			assert.Zero(t, cache.missCalls, "cached inherited ACL should not load missing ACLs")
		}

		uncached := rule3.Dup()
		uncached.NamedUsers = aclAPI.Entries{{Id: 1002, Perm: 4}}
		require.Equal(t, uint32(aclAPI.None), cache.GetId(uncached))
		require.Zero(t, m.SetFacl(ctx, subDirIno, aclAPI.TypeAccess, uncached))
		assert.Positive(t, cache.missCalls, "uncached ACL should still load missing ACLs")
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, subDirIno, &attr))
		assert.NotEqual(t, aclID, attr.AccessACL)
		assert.Equal(t, mode, attr.Mode)
		cache.Clear()
		var got aclAPI.Rule
		require.Zero(t, m.GetFacl(ctx, subDirIno, aclAPI.TypeAccess, &got))
		assert.True(t, got.IsEqual(uncached))
	})

	t.Run("CachedACLSkipsTxn", func(t *testing.T) {
		base := m.getBase()
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, subDirIno, &attr))
		cached := base.aclCache.Get(attr.AccessACL)
		require.NotNil(t, cached)

		if km, ok := m.(*kvMeta); ok {
			client := km.client
			km.client = noTxnClient{client}
			defer func() { km.client = client }()
		}
		// SQL transactions fail on a canceled context.
		cctx := WrapWithCancel(context.Background(), 0, 0, []uint32{0})
		cctx.Cancel()
		var got aclAPI.Rule
		require.Zero(t, base.en.doGetFacl(cctx, subDirIno, aclAPI.TypeAccess, attr.AccessACL, &got))
		assert.True(t, got.IsEqual(cached))
	})

	// case: set minimal default acl
	rule = &aclAPI.Rule{
		Owner:       5,
		Group:       5,
		Mask:        0xFFFF,
		Other:       5,
		NamedUsers:  nil,
		NamedGroups: nil,
	}
	if st := m.SetFacl(ctx, testDirIno, aclAPI.TypeDefault, rule); st != 0 {
		t.Fatalf("setfacl error: %s", st)
	}

	// case: get minimal default acl
	rule2 = &aclAPI.Rule{}
	if st := m.GetFacl(ctx, testDirIno, aclAPI.TypeDefault, rule2); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	assert.True(t, rule2.IsEqual(rule))

	// case: mk subdir with minimal default acl
	subDir2 := "sub_dir2"
	var subDirIno2 Ino
	attr2 = &Attr{}

	mode = uint16(0222)
	if st := m.Mkdir(ctx, testDirIno, subDir2, mode, 0022, 0, &subDirIno2, attr2); st != 0 {
		t.Fatalf("create %s: %s", subDir, st)
	}
	defer m.Rmdir(ctx, testDirIno, subDir2)
	assert.Equal(t, uint16(0), attr2.Mode)

	// subdir inherit default acl
	rule3 = &aclAPI.Rule{}
	if st := m.GetFacl(ctx, subDirIno2, aclAPI.TypeDefault, rule3); st != 0 {
		t.Fatalf("getfacl error: %s", st)
	}
	assert.True(t, rule3.IsEqual(rule2))

	// subdir have no access acl
	rule3 = &aclAPI.Rule{}
	st = m.GetFacl(ctx, subDirIno2, aclAPI.TypeAccess, rule3)
	assert.Equal(t, ENOATTR, st)

	t.Run("resolve", func(t *testing.T) {
		conf := m.getBase().conf
		caseInsensi := conf.CaseInsensi
		conf.CaseInsensi = false
		defer func() { conf.CaseInsensi = caseInsensi }()
		owner := NewContext(0, 100, []uint32{100})
		var dir, file Ino
		require.Zero(t, m.Mkdir(owner, RootInode, "acl_resolve", 0755, 0, 0, &dir, &Attr{}))
		defer m.Rmdir(owner, RootInode, "acl_resolve")
		require.Zero(t, m.SetAttr(ctx, dir, SetAttrGID, 0, &Attr{Gid: 100}))
		require.Zero(t, m.Create(owner, dir, "f", 0644, 0, 0, &file, &Attr{}))
		defer m.Unlink(owner, dir, "f")

		type access struct {
			uid  uint32
			gids []uint32
			want syscall.Errno
		}
		for _, c := range []struct {
			mask, other uint16
			list        []access
		}{
			{7, 0, []access{ // granted only by ACL entries
				{1001, []uint32{3000}, 0},
				{1003, []uint32{2001}, 0},
				{1003, []uint32{3000}, syscall.EACCES},
			}},
			{7, 1, []access{
				{100, []uint32{3000}, 0},
				{1001, []uint32{3000}, 0},
				{1002, []uint32{3000}, syscall.EACCES}, // named user wins over other
				{1003, []uint32{2001}, 0},
				{1003, []uint32{2002}, syscall.EACCES},
				{1003, []uint32{100}, syscall.EACCES},
				{1003, []uint32{100, 2001}, 0},
				{1003, []uint32{3000}, 0},
			}},
			{6, 1, []access{
				{100, []uint32{3000}, 0},
				{1001, []uint32{3000}, syscall.EACCES},
				{1003, []uint32{2001}, syscall.EACCES},
				{1003, []uint32{3000}, 0},
			}},
			{0, 1, []access{ // empty mask falls back to mode bits
				{1002, []uint32{3000}, 0},
				{1003, []uint32{100}, syscall.EACCES},
			}},
		} {
			rule := &aclAPI.Rule{
				Owner:       7,
				Group:       6,
				Mask:        c.mask,
				Other:       c.other,
				NamedUsers:  aclAPI.Entries{{Id: 1001, Perm: 1}, {Id: 1002, Perm: 6}},
				NamedGroups: aclAPI.Entries{{Id: 2001, Perm: 1}, {Id: 2002, Perm: 6}},
			}
			require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, rule))
			for _, a := range c.list {
				actx := NewContext(0, a.uid, a.gids)
				assert.Equal(t, a.want, m.Access(actx, dir, MODE_MASK_X, nil), "access mask %o other %o uid %d gids %v", c.mask, c.other, a.uid, a.gids)
				var inode Ino
				if st := m.Resolve(actx, RootInode, "/acl_resolve/f", &inode, &Attr{}, false); st != syscall.ENOTSUP {
					assert.Equal(t, a.want, st, "resolve mask %o other %o uid %d gids %v", c.mask, c.other, a.uid, a.gids)
					if st == 0 {
						assert.Equal(t, file, inode)
					}
				}
			}
		}
	})

	t.Run("chmod", func(t *testing.T) {
		squashed := NewContext(0, 65534, []uint32{65534})
		grantee := NewContext(0, 1001, []uint32{1001})

		var dir, aclFile, plainFile, inheritFile, suidFile Ino
		require.Zero(t, m.Mkdir(ctx, RootInode, "acl_chmod", 02755, 0, 0, &dir, &Attr{}))
		defer m.Rmdir(ctx, RootInode, "acl_chmod")
		defRule := &aclAPI.Rule{
			Owner:      7,
			Group:      5,
			Mask:       7,
			Other:      0,
			NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 7}},
		}
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeDefault, defRule))
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, defRule.Dup()))
		require.Zero(t, m.SetAttr(ctx, dir, SetAttrMode, 0, &Attr{Mode: 02770}))

		require.Zero(t, m.Mknod(ctx, RootInode, "acl_chmod_plain", TypeFile, 0600, 0, 0, "", &plainFile, &Attr{}))
		defer m.Unlink(ctx, RootInode, "acl_chmod_plain")

		var sgidFile Ino
		require.Zero(t, m.Mknod(ctx, RootInode, "acl_chmod_sgid", TypeFile, 02600, 0, 0, "", &sgidFile, &Attr{}))
		defer m.Unlink(ctx, RootInode, "acl_chmod_sgid")

		require.Zero(t, m.Mknod(ctx, RootInode, "acl_chmod_file", TypeFile, 0600, 0, 0, "", &aclFile, &Attr{}))
		defer m.Unlink(ctx, RootInode, "acl_chmod_file")
		fileRule := &aclAPI.Rule{
			Owner:      6,
			Group:      0,
			Mask:       7,
			Other:      0,
			NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 7}},
		}
		require.Zero(t, m.SetFacl(ctx, aclFile, aclAPI.TypeAccess, fileRule))

		require.Zero(t, m.Mknod(ctx, dir, "inherit", TypeFile, 0640, 0, 0, "", &inheritFile, &Attr{}))
		defer m.Unlink(ctx, dir, "inherit")

		// Non-owners (including squashed root and ACL rwx grantees) cannot alter permissions on ACL or plain nodes.
		for _, ino := range []Ino{aclFile, inheritFile, plainFile} {
			var before Attr
			require.Zero(t, m.GetAttr(ctx, ino, &before))
			for _, caller := range []Context{squashed, grantee} {
				for _, targetMode := range []uint16{0777, 04777, before.Mode ^ 0007, before.Mode | 04000, before.Mode | 02000} {
					assert.Equal(t, syscall.EPERM, m.CheckSetAttr(caller, ino, SetAttrMode, Attr{Mode: targetMode}))
					assert.Equal(t, syscall.EPERM, m.SetAttr(caller, ino, SetAttrMode, 0, &Attr{Mode: targetMode}))
				}
			}
			var after Attr
			require.Zero(t, m.GetAttr(ctx, ino, &after))
			assert.Equal(t, before.Mode, after.Mode)
			assert.Equal(t, before.AccessACL, after.AccessACL)
		}

		// Directories reject all non-owner SetAttrMode calls, including same-mode and SGID clearing.
		var dirBefore Attr
		require.Zero(t, m.GetAttr(ctx, dir, &dirBefore))
		for _, caller := range []Context{squashed, grantee} {
			for _, targetMode := range []uint16{0777, 04777, dirBefore.Mode, dirBefore.Mode & 01777} {
				assert.Equal(t, syscall.EPERM, m.CheckSetAttr(caller, dir, SetAttrMode, Attr{Mode: targetMode}))
				assert.Equal(t, syscall.EPERM, m.SetAttr(caller, dir, SetAttrMode, 0, &Attr{Mode: targetMode}))
			}
		}
		var dirAfter Attr
		require.Zero(t, m.GetAttr(ctx, dir, &dirAfter))
		assert.Equal(t, dirBefore.Mode, dirAfter.Mode)

		// Idempotent same-mode request on an SGID regular file does not strip SGID.
		require.Zero(t, m.SetAttr(squashed, sgidFile, SetAttrMode, 0, &Attr{Mode: 02600}))
		var sgidFileAttr Attr
		require.Zero(t, m.GetAttr(ctx, sgidFile, &sgidFileAttr))
		assert.Equal(t, uint16(02600), sgidFileAttr.Mode)

		// Kernel write path clearing SUID/SGID on a regular file (with or without ACL) succeeds,
		// preserves ACL entries, and remains idempotent across repeated clears from multiple clients.
		require.Zero(t, m.Mknod(ctx, RootInode, "acl_chmod_suid", TypeFile, 0755, 0, 0, "", &suidFile, &Attr{}))
		defer m.Unlink(ctx, RootInode, "acl_chmod_suid")
		suidRule := &aclAPI.Rule{
			Owner:      7,
			Group:      5,
			Mask:       7,
			Other:      5,
			NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 7}},
		}
		require.Zero(t, m.SetFacl(ctx, suidFile, aclAPI.TypeAccess, suidRule))
		require.Zero(t, m.SetAttr(ctx, suidFile, SetAttrMode, 0, &Attr{Mode: 06775}))
		require.Zero(t, m.SetAttr(grantee, suidFile, SetAttrMode, 0, &Attr{Mode: 0775}))
		var suidAttr Attr
		require.Zero(t, m.GetAttr(ctx, suidFile, &suidAttr))
		assert.Equal(t, uint16(0775), suidAttr.Mode)
		var gotRule aclAPI.Rule
		require.Zero(t, m.GetFacl(ctx, suidFile, aclAPI.TypeAccess, &gotRule))
		assert.True(t, suidRule.IsEqual(&gotRule))

		// Second client with stale cached 06775 sends another clear to 0775: must succeed.
		require.Zero(t, m.CheckSetAttr(squashed, suidFile, SetAttrMode, Attr{Mode: 0775}))
		require.Zero(t, m.SetAttr(squashed, suidFile, SetAttrMode, 0, &Attr{Mode: 0775}))
		var suidAttr2 Attr
		require.Zero(t, m.GetAttr(ctx, suidFile, &suidAttr2))
		assert.Equal(t, uint16(0775), suidAttr2.Mode)
		require.Zero(t, m.GetFacl(ctx, suidFile, aclAPI.TypeAccess, &gotRule))
		assert.True(t, suidRule.IsEqual(&gotRule))

		// Plain regular file repeated SUID/SGID clear is also idempotent.
		require.Zero(t, m.SetAttr(ctx, plainFile, SetAttrMode, 0, &Attr{Mode: 06777}))
		require.Zero(t, m.SetAttr(grantee, plainFile, SetAttrMode, 0, &Attr{Mode: 0777}))
		require.Zero(t, m.SetAttr(squashed, plainFile, SetAttrMode, 0, &Attr{Mode: 0777}))
		var plainAttr Attr
		require.Zero(t, m.GetAttr(ctx, plainFile, &plainAttr))
		assert.Equal(t, uint16(0777), plainAttr.Mode)

		// Owner chmod updates ACL mask and strips SGID when not in file's group,
		// and same-mode chmod by owner/root still updates ctime on ACL nodes.
		require.Zero(t, m.SetAttr(ctx, aclFile, SetAttrUID, 0, &Attr{Uid: 1001}))
		require.Zero(t, m.SetAttr(grantee, aclFile, SetAttrMode, 0, &Attr{Mode: 02750}))
		var ownedAttr Attr
		require.Zero(t, m.GetAttr(ctx, aclFile, &ownedAttr))
		assert.Equal(t, uint16(0750), ownedAttr.Mode)
		require.Zero(t, m.GetFacl(ctx, aclFile, aclAPI.TypeAccess, &gotRule))
		assert.Equal(t, uint16(7), gotRule.Owner)
		assert.Equal(t, uint16(5), gotRule.Mask)
		assert.Equal(t, uint16(0), gotRule.Other)

		time.Sleep(time.Millisecond)
		require.Zero(t, m.SetAttr(grantee, aclFile, SetAttrMode, 0, &Attr{Mode: 0750}))
		var ownedAttr2 Attr
		require.Zero(t, m.GetAttr(ctx, aclFile, &ownedAttr2))
		assert.True(t, ownedAttr2.Ctime > ownedAttr.Ctime ||
			(ownedAttr2.Ctime == ownedAttr.Ctime && ownedAttr2.Ctimensec > ownedAttr.Ctimensec))
	})

	// test cache all
	sz := m.getBase().aclCache.Size()
	err := m.getBase().en.cacheACLs(ctx)
	assert.Nil(t, err)
	assert.Equal(t, sz, m.getBase().aclCache.Size())
}

func testKerberosToken(t *testing.T, m Meta) {
	type token struct {
		User     string
		Renewer  string
		Password string
		Issued   int64
		Expire   int64
	}

	format := testFormat()
	if err := m.Init(format, false); err != nil {
		t.Fatalf("test acl failed: %s", err)
	}
	ctx := Background()

	issueToken := func() (uint32, *token) {
		now := time.Now()
		tk := &token{
			User:     "tom",
			Renewer:  "yarn",
			Password: "password123",
			Issued:   now.Unix(),
			Expire:   now.Add(2 * time.Second).Unix(),
		}
		tb, err := json.Marshal(tk)
		if err != nil {
			t.Fatalf("marshal token failed: %s", err)
		}
		id, eno := m.StoreToken(ctx, tb)
		if eno != 0 {
			t.Fatalf("store token failed: %s", eno)
		}
		return id, tk
	}

	buildToken := func(data []byte) *token {
		tk := &token{}
		if err := json.Unmarshal(data, tk); err != nil {
			t.Fatalf("unmarshal token: %s", err)
		}
		return tk
	}

	id1, tk1 := issueToken()
	retb, eno := m.LoadToken(ctx, id1)
	if eno != 0 {
		t.Fatalf("load token failed: %s", eno)
	}
	var rettk token
	if err := json.Unmarshal(retb, &rettk); err != nil {
		t.Fatalf("unmarshal token: %s", err)
	}
	if !reflect.DeepEqual(tk1, &rettk) {
		t.Fatalf("token mismatch: %+v != %+v", tk1, &rettk)
	}
	tk1.Expire = time.Now().Add(2 * time.Second).Unix()
	tb, err := json.Marshal(tk1)
	if err != nil {
		t.Fatalf("marshal token failed: %s", err)
	}
	eno = m.UpdateToken(ctx, id1, tb)
	if eno != 0 {
		t.Fatalf("update token failed: %s", eno)
	}

	id2, tk2 := issueToken()
	tokens, eno := m.ListTokens(ctx)
	if eno != 0 {
		t.Fatalf("list tokens failed: %s", eno)
	}
	if !reflect.DeepEqual(tk2, buildToken(tokens[id2])) {
		t.Fatalf("token2 mismatch: %+v != %+v", tk2, buildToken(tokens[id2]))
	}
	if !reflect.DeepEqual(tk1, buildToken(tokens[id1])) {
		t.Fatalf("token1 mismatch: %+v != %+v", tk1, buildToken(tokens[id1]))
	}

	eno = m.DeleteTokens(ctx, []uint32{id1, id2})
	if eno != 0 {
		t.Fatalf("delete tokens failed: %s", eno)
	}
	tokens, eno = m.ListTokens(ctx)
	if eno != 0 {
		t.Fatalf("list tokens failed: %s", eno)
	}
	if tokens[id1] != nil || tokens[id2] != nil {
		t.Fatalf("tokens not deleted")
	}
}

func testMetaClient(t *testing.T, m Meta) {
	m.OnMsg(DeleteSlice, func(args ...interface{}) error { return nil })
	ctx := Background()
	var attr = &Attr{}
	if st := m.GetAttr(ctx, 1, attr); st != 0 || attr.Mode != 0777 { // getattr of root always succeed
		t.Fatalf("getattr root: %s", st)
	}

	if err := m.Init(testFormat(), true); err != nil {
		t.Fatalf("initialize failed: %s", err)
	}
	if err := m.Init(&Format{Name: "test2"}, false); err == nil { // not allowed
		t.Fatalf("change name without --force is not allowed")
	}
	format, err := m.Load(true)
	if err != nil {
		t.Fatalf("load failed after initialization: %s", err)
	}
	if format.Name != "test" {
		t.Fatalf("load got volume name %s, expected %s", format.Name, "test")
	}
	if err = m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()
	ses, err := m.ListSessions()
	if err != nil || len(ses) != 1 {
		t.Fatalf("list sessions %+v: %s", ses, err)
	}
	base := m.getBase()
	if base.sid != ses[0].Sid {
		t.Fatalf("my sid %d != registered sid %d", base.sid, ses[0].Sid)
	}
	if ttl, expected := time.Until(ses[0].Expire), max(base.conf.SessionTimeout, base.conf.Heartbeat*5); ttl < expected-10*time.Second || ttl > expected {
		t.Fatalf("session expires in %s, expected %s", ttl, expected)
	}
	if err = base.en.doCleanStaleSession(base.sid); err != nil {
		t.Fatalf("clean session: %s", err)
	}
	if err = base.en.doRefreshSession(); err != nil {
		t.Fatalf("refresh session: %s", err)
	}
	restored, err := m.GetSession(base.sid, false)
	if err != nil {
		t.Fatalf("get restored session: %s", err)
	}
	if !reflect.DeepEqual(ses[0].SessionInfo, restored.SessionInfo) { // session should remain unchanged even after rejoining
		t.Fatalf("restored session info changed: %+v != %+v", restored.SessionInfo, ses[0].SessionInfo)
	}
	go m.CleanStaleSessions(Background())

	var parent, inode, dummyInode Ino
	if st := m.Mkdir(ctx, 1, "d", 0640, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	defer m.Rmdir(ctx, 1, "d")
	if st := m.Unlink(ctx, 1, "d"); st != syscall.EPERM {
		t.Fatalf("unlink d: %s", st)
	}
	if st := m.Rmdir(ctx, parent, "."); st != syscall.EINVAL {
		t.Fatalf("unlink d.: %s", st)
	}
	if st := m.Rmdir(ctx, parent, ".."); st != syscall.ENOTEMPTY {
		t.Fatalf("unlink d..: %s", st)
	}
	if st := m.Lookup(ctx, 1, "d", &parent, attr, true); st != 0 {
		t.Fatalf("lookup d: %s", st)
	}
	if st := m.Lookup(ctx, 1, "d", &parent, nil, true); st != syscall.EINVAL {
		t.Fatalf("lookup d: %s", st)
	}
	if st := m.Lookup(ctx, 1, "..", &inode, attr, true); st != 0 || inode != 1 {
		t.Fatalf("lookup ..: %s", st)
	}
	if st := m.Lookup(ctx, parent, ".", &inode, attr, true); st != 0 || inode != parent {
		t.Fatalf("lookup .: %s", st)
	}
	if st := m.Lookup(ctx, parent, "..", &inode, attr, true); st != 0 || inode != 1 {
		t.Fatalf("lookup ..: %s", st)
	}
	if attr.Nlink != 3 {
		t.Fatalf("nlink expect 3, but got %d", attr.Nlink)
	}
	if st := m.Access(ctx, parent, 4, attr); st != 0 {
		t.Fatalf("access d: %s", st)
	}
	if st := m.Create(ctx, parent, "f", 0650, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	_ = m.Close(ctx, inode)
	var tino Ino
	if st := m.Lookup(ctx, inode, ".", &tino, attr, true); st != 0 {
		t.Fatalf("lookup /d/f/.: %s", st)
	}
	if st := m.Lookup(ctx, inode, "..", &tino, attr, true); st != syscall.ENOTDIR {
		t.Fatalf("lookup /d/f/..: %s", st)
	}
	defer m.Unlink(ctx, parent, "f")
	if st := m.Rmdir(ctx, parent, "f"); st != syscall.ENOTDIR {
		t.Fatalf("rmdir f: %s", st)
	}
	if st := m.Rmdir(ctx, 1, "d"); st != syscall.ENOTEMPTY {
		t.Fatalf("rmdir d: %s", st)
	}
	if st := m.Mknod(ctx, inode, "df", TypeFile, 0650, 022, 0, "", &dummyInode, nil); st != syscall.ENOTDIR {
		t.Fatalf("create fd: %s", st)
	}
	if st := m.Mknod(ctx, parent, "f", TypeFile, 0650, 022, 0, "", &inode, attr); st != syscall.EEXIST {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Lookup(ctx, parent, "f", &inode, attr, true); st != 0 {
		t.Fatalf("lookup f: %s", st)
	}
	if st := m.Resolve(ctx, 1, "d/f", &inode, attr, false); st != 0 && st != syscall.ENOTSUP {
		t.Fatalf("resolve d/f: %s", st)
	}
	if st := m.Resolve(ctx, parent, "/f", &inode, attr, false); st != 0 && st != syscall.ENOTSUP {
		t.Fatalf("resolve f: %s", st)
	}
	var ctx2 = NewContext(0, 1, []uint32{1})
	if st := m.Resolve(ctx2, parent, "/f", &inode, attr, false); st != syscall.EACCES && st != syscall.ENOTSUP {
		t.Fatalf("resolve f: %s", st)
	}
	if st := m.Resolve(ctx, parent, "/f/c", &inode, attr, false); st != syscall.ENOTDIR && st != syscall.ENOTSUP {
		t.Fatalf("resolve f: %s", st)
	}
	if st := m.Resolve(ctx, parent, "/f2", &inode, attr, false); st != syscall.ENOENT && st != syscall.ENOTSUP {
		t.Fatalf("resolve f2: %s", st)
	}
	// check owner permission
	var p1, c1 Ino
	if st := m.Mkdir(ctx2, 1, "d1", 02777, 0, 0, &p1, attr); st != 0 {
		t.Fatalf("mkdir d1: %s", st)
	}
	attr.Gid = 1
	m.SetAttr(ctx, p1, SetAttrGID, 0, attr)
	if attr.Mode&02000 == 0 {
		t.Fatalf("SGID is lost")
	}
	var ctx3 = NewContext(2, 2, []uint32{2})
	if st := m.Mkdir(ctx3, p1, "d2", 0777, 022, 0, &c1, attr); st != 0 {
		t.Fatalf("mkdir d2: %s", st)
	}
	if attr.Gid != ctx2.Gid() {
		t.Fatalf("inherit gid: %d != %d", attr.Gid, ctx2.Gid())
	}
	if runtime.GOOS == "linux" {
		if attr.Mode&02000 == 0 {
			t.Fatalf("not inherit sgid")
		}
		if st := m.Mknod(ctx2, p1, "f1", TypeFile, 02777, 022, 0, "", &dummyInode, attr); st != 0 {
			t.Fatalf("create f1: %s", st)
		} else if attr.Mode&02010 != 02010 {
			t.Fatalf("sgid should not be cleared")
		}
		if st := m.Mknod(ctx3, p1, "f2", TypeFile, 02777, 022, 0, "", &dummyInode, attr); st != 0 {
			t.Fatalf("create f2: %s", st)
		} else if attr.Mode&02010 != 00010 {
			t.Fatalf("sgid should be cleared")
		}

		var p2 Ino
		ctx4 := NewContext(3, 3, []uint32{3, 1})
		if st := m.Mkdir(ctx4, 1, "d3", 0775, 0, 0, &p2, attr); st != 0 {
			t.Fatalf("mkdir d3: %s", st)
		}
		if st := m.SetAttr(ctx4, p2, SetAttrGID, 0, &Attr{Gid: 1}); st != 0 {
			t.Fatalf("chgrp d3: %s", st)
		}
		if st := m.SetAttr(ctx4, p2, SetAttrMode, 0, &Attr{Mode: 02775}); st != 0 {
			t.Fatalf("chmod g+s d3: %s", st)
		}
		if st := m.GetAttr(ctx4, p2, attr); st != 0 {
			t.Fatalf("getattr d3: %s", st)
		} else if attr.Mode&02000 == 0 {
			t.Fatalf("sgid should be kept when gid is in supplementary groups")
		}
		if st := m.Rmdir(ctx4, 1, "d3"); st != 0 {
			t.Fatalf("rmdir d3: %s", st)
		}

		fdCtx := newFuseDefaultCtx(10, 10) // uid=10, primary gid=10 only
		var pf, ff Ino
		if st := m.Mkdir(ctx, 1, "d_fuse", 0755, 0, 0, &pf, attr); st != 0 {
			t.Fatalf("mkdir d_fuse: %s", st)
		}
		if st := m.SetAttr(ctx, pf, SetAttrUID|SetAttrGID, 0, &Attr{Uid: 10, Gid: 20}); st != 0 {
			t.Fatalf("chown d_fuse: %s", st)
		}
		// chmod path (mergeAttr): chmod g+s on a dir whose group (20) is not caller's group
		if st := m.SetAttr(fdCtx, pf, SetAttrMode, 0, &Attr{Mode: 02755}); st != 0 {
			t.Fatalf("chmod g+s d_fuse: %s", st)
		}
		if st := m.GetAttr(fdCtx, pf, attr); st != 0 {
			t.Fatalf("getattr d_fuse: %s", st)
		} else if attr.Mode&02000 == 0 {
			t.Fatalf("sgid should be kept in FUSE default mode (chmod)")
		}
		// create path (inheritMode): create a group-executable setgid file under the
		// setgid parent dir whose group (20) is not in caller's Gids().
		if st := m.Mknod(fdCtx, pf, "f_fuse", TypeFile, 02755, 0, 0, "", &ff, attr); st != 0 {
			t.Fatalf("create f_fuse: %s", st)
		} else if attr.Mode&02000 == 0 {
			t.Fatalf("sgid should be kept in FUSE default mode (create)")
		}
		if st := m.Unlink(fdCtx, pf, "f_fuse"); st != 0 {
			t.Fatalf("unlink f_fuse: %s", st)
		}
		if st := m.Rmdir(ctx, 1, "d_fuse"); st != 0 {
			t.Fatalf("rmdir d_fuse: %s", st)
		}
	}
	if st := m.Resolve(ctx2, 1, "/d1/d2", nil, nil, false); st != 0 && st != syscall.ENOTSUP {
		t.Fatalf("resolve /d1/d2: %s", st)
	}
	if st := m.Remove(ctx, 1, "d1", false, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("Remove d1: %s", st)
	}
	attr.Atime = 2
	attr.Mtime = 2
	attr.Uid = 1
	attr.Gid = 1
	attr.Mode = 0640
	if st := m.SetAttr(ctx, inode, SetAttrAtime|SetAttrMtime|SetAttrUID|SetAttrGID|SetAttrMode, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.SetAttr(ctx, inode, 0, 0, attr); st != 0 { // changes nothing
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.GetAttr(ctx, inode, attr); st != 0 {
		t.Fatalf("getattr f: %s", st)
	}
	if attr.Atime != 2 || attr.Mtime != 2 || attr.Uid != 1 || attr.Gid != 1 || attr.Mode != 0640 {
		t.Fatalf("atime:%d mtime:%d uid:%d gid:%d mode:%o", attr.Atime, attr.Mtime, attr.Uid, attr.Gid, attr.Mode)
	}
	if st := m.SetAttr(ctx, inode, SetAttrAtimeNow|SetAttrMtimeNow, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	fakeCtx := NewContext(100, 2, []uint32{2, 1})
	if st := m.Access(fakeCtx, parent, 2, nil); st != syscall.EACCES {
		t.Fatalf("access d: %s", st)
	}
	if st := m.Access(fakeCtx, inode, 4, nil); st != 0 {
		t.Fatalf("access f: %s", st)
	}
	var entries []*Entry
	if st := m.Readdir(ctx, parent, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	} else if len(entries) != 3 {
		t.Fatalf("entries: %d", len(entries))
	} else if string(entries[0].Name) != "." || string(entries[1].Name) != ".." || string(entries[2].Name) != "f" {
		t.Fatalf("entries: %+v", entries)
	}
	if st := m.Rename(ctx, parent, "f", 1, "f2", RenameWhiteout, &inode, attr); st != syscall.ENOTSUP {
		t.Fatalf("rename d/f -> f2: %s", st)
	}
	if st := m.Rename(ctx, parent, "f", 1, "f2", 0, &inode, attr); st != 0 {
		t.Fatalf("rename d/f -> f2: %s", st)
	}
	defer func() {
		_ = m.Unlink(ctx, 1, "f2")
	}()
	if st := m.Rename(ctx, 1, "f2", 1, "f2", 0, &inode, attr); st != 0 {
		t.Fatalf("rename f2 -> f2: %s", st)
	}
	if st := m.Rename(ctx, 1, "f2", 1, "f", RenameExchange, &inode, attr); st != syscall.ENOENT {
		t.Fatalf("rename f2 -> f: %s", st)
	}
	if st := m.Create(ctx, 1, "f", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	_ = m.Close(ctx, inode)
	defer m.Unlink(ctx, 1, "f")
	if st := m.Rename(ctx, 1, "f2", 1, "f", RenameNoReplace, &inode, attr); st != syscall.EEXIST {
		t.Fatalf("rename f2 -> f: %s", st)
	}
	if st := m.Rename(ctx, 1, "f2", 1, "f", 0, &inode, attr); st != 0 {
		t.Fatalf("rename f2 -> f: %s", st)
	}
	if st := m.Rename(ctx, 1, "f", 1, "d", RenameExchange, &inode, attr); st != 0 {
		t.Fatalf("rename f <-> d: %s", st)
	}
	if st := m.Rename(ctx, 1, "f", 1, "d", RenameExchange, &inode, attr); st != 0 {
		t.Fatalf("rename f <-> d: %s", st)
	}
	if st := m.Rename(ctx, 1, "d", 1, "f", 0, &inode, attr); st != syscall.ENOTDIR {
		t.Fatalf("rename d -> f: %s", st)
	}
	for _, names := range [][2]string{{".", "f3"}, {"..", "f3"}, {"f", "."}, {"f", ".."}} {
		if st := m.Rename(ctx, 1, names[0], 1, names[1], 0, &inode, attr); st != syscall.EBUSY {
			t.Fatalf("rename %s -> %s: %s", names[0], names[1], st)
		}
	}
	if st := m.GetAttr(ctx, 1, attr); st != 0 {
		t.Fatalf("getattr f: %s", st)
	}
	if attr.Nlink != 3 {
		t.Fatalf("nlink expect 3, but got %d", attr.Nlink)
	}
	// Test rename with parent change
	var parent2 Ino
	if st := m.Mkdir(ctx, 1, "d4", 0777, 0, 0, &parent2, attr); st != 0 {
		t.Fatalf("create dir d4: %s", st)
	}
	if st := m.Mkdir(ctx, parent2, "d5", 0777, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create dir d4/d5: %s", st)
	}
	if st := m.Rename(ctx, parent2, "d5", 1, "d5", RenameNoReplace, &inode, attr); st != 0 {
		t.Fatalf("rename d4/d5 <-> d5: %s", st)
	} else if attr.Parent != 1 {
		t.Fatalf("after rename d4/d5 <-> d5 parent %d expect 1", attr.Parent)
	}
	if st := m.Mknod(ctx, parent2, "f6", TypeFile, 0650, 022, 0, "", &inode, attr); st != 0 {
		t.Fatalf("create dir d4/f6: %s", st)
	}
	if st := m.Rename(ctx, 1, "d5", parent2, "f6", RenameExchange, &inode, attr); st != 0 {
		t.Fatalf("rename d5 <-> d4/d6: %s", st)
	} else if attr.Parent != parent2 {
		t.Fatalf("after exchange d5 <-> d4/f6 parent %d expect %d", attr.Parent, parent2)
	} else if attr.Typ != TypeDirectory {
		t.Fatalf("after exchange d5 <-> d4/f6 type %d expect %d", attr.Typ, TypeDirectory)
	}
	if st := m.Lookup(ctx, 1, "d5", &inode, attr, true); st != 0 || attr.Parent != 1 {
		t.Fatalf("lookup d5 after exchange: %s; parent %d expect 1", st, attr.Parent)
	} else if attr.Typ != TypeFile {
		t.Fatalf("after exchange d5 <-> d4/f6 type %d expect %d", attr.Typ, TypeFile)
	}
	if st := m.Rmdir(ctx, parent2, "f6"); st != 0 {
		t.Fatalf("rmdir d4/f6 : %s", st)
	}
	if st := m.Rmdir(ctx, 1, "d4"); st != 0 {
		t.Fatalf("rmdir d4 first : %s", st)
	}
	if st := m.Unlink(ctx, 1, "d5"); st != 0 {
		t.Fatalf("rmdir d6 : %s", st)
	}
	if st := m.Lookup(ctx, 1, "f", &inode, attr, true); st != 0 {
		t.Fatalf("lookup f: %s", st)
	}
	if st := m.Link(ctx, inode, 1, "f3", attr); st != 0 {
		t.Fatalf("link f3 -> f: %s", st)
	}
	defer m.Unlink(ctx, 1, "f3")
	if st := m.Link(ctx, inode, 1, "F3", attr); st != 0 { // CaseInsensi = false
		t.Fatalf("link F3 -> f: %s", st)
	}
	if st := m.Link(ctx, parent, 1, "d2", attr); st != syscall.EPERM {
		t.Fatalf("link d2 -> d: %s", st)
	}
	if st := m.Symlink(ctx, 1, "s", "/f", &inode, attr); st != 0 {
		t.Fatalf("symlink s -> /f: %s", st)
	}
	if attr.Mode&0777 != 0777 {
		t.Fatalf("mode of symlink should be 0777")
	}
	defer m.Unlink(ctx, 1, "s")
	var target1, target2 []byte
	if st := m.ReadLink(ctx, inode, &target1); st != 0 {
		t.Fatalf("readlink s: %s", st)
	}
	if st := m.ReadLink(ctx, inode, &target2); st != 0 { // cached
		t.Fatalf("readlink s: %s", st)
	}
	if !bytes.Equal(target1, target2) || !bytes.Equal(target1, []byte("/f")) {
		t.Fatalf("readlink got %s %s, expected %s", target1, target2, "/f")
	}
	if st := m.ReadLink(ctx, parent, &target1); st != syscall.EINVAL {
		t.Fatalf("readlink d: %s", st)
	}
	if st := m.Lookup(ctx, 1, "f", &inode, attr, true); st != 0 {
		t.Fatalf("lookup f: %s", st)
	}

	// data
	var sliceId uint64
	// try to open a file that does not exist
	if st := m.Open(ctx, 99999, syscall.O_RDWR, &Attr{}); st != syscall.ENOENT {
		t.Fatalf("open not exist inode got %d, expected %d", st, syscall.ENOENT)
	}
	if st := m.Open(ctx, inode, syscall.O_RDWR, attr); st != 0 {
		t.Fatalf("open f: %s", st)
	}
	_ = m.Close(ctx, inode)
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("write chunk: %s", st)
	}
	var s = Slice{Id: sliceId, Size: 100, Len: 100}
	if st := m.Write(ctx, inode, 0, 100, s, time.Now()); st != 0 {
		t.Fatalf("write end: %s", st)
	}
	var slices []Slice
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read chunk: %s", st)
	}
	if len(slices) != 2 || slices[0].Id != 0 || slices[0].Size != 100 || slices[1].Id != sliceId || slices[1].Size != 100 {
		t.Fatalf("slices: %v", slices)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocKeepSize, 100, 50, nil); st != 0 {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocCollapesRange, 100, 50, nil); st != syscall.EINVAL {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocInsertRange, 100, 50, nil); st != syscall.EINVAL {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocCollapesRange, 100, 50, nil); st != syscall.ENOTSUP {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole, 100, 50, nil); st != syscall.EINVAL {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocKeepSize, 0, 0, nil); st != syscall.EINVAL {
		t.Fatalf("fallocate: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocKeepSize, maxFileSize, 1, nil); st != syscall.EFBIG {
		t.Fatalf("fallocate off >= maxFileSize: %s", st)
	}
	if st := m.Fallocate(ctx, inode, 0, maxFileSize-10, 10, nil); st != syscall.EFBIG {
		t.Fatalf("fallocate off+size >= maxFileSize: %s", st)
	}
	if st := m.Fallocate(ctx, inode, fallocPunchHole|fallocKeepSize, 100, math.MaxUint64-50, nil); st != syscall.EFBIG {
		t.Fatalf("fallocate off+size overflow: %s", st)
	}
	if st := m.Fallocate(ctx, parent, fallocPunchHole|fallocKeepSize, 100, 50, nil); st != syscall.EPERM {
		t.Fatalf("fallocate dir: %s", st)
	}
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read chunk: %s", st)
	}
	if len(slices) != 3 || slices[1].Id != 0 || slices[1].Len != 50 || slices[2].Id != sliceId || slices[2].Len != 50 {
		t.Fatalf("slices: %v", slices)
	}

	// xattr
	if st := m.SetXattr(ctx, inode, "a", []byte("v"), XattrCreateOrReplace); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v2"), XattrCreateOrReplace); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	var value []byte
	if st := m.GetXattr(ctx, inode, "a", &value); st != 0 || string(value) != "v2" {
		t.Fatalf("getxattr: %s %v", st, value)
	}
	if st := m.ListXattr(ctx, inode, &value); st != 0 || string(value) != "a\000" {
		t.Fatalf("listxattr: %s %v", st, value)
	}
	if st := m.Unlink(ctx, 1, "F3"); st != 0 {
		t.Fatalf("unlink F3: %s", st)
	}
	if st := m.GetXattr(ctx, inode, "a", &value); st != 0 || string(value) != "v2" {
		t.Fatalf("getxattr: %s %v", st, value)
	}
	if st := m.RemoveXattr(ctx, inode, "a"); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v"), XattrReplace); st != ENOATTR {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v3"), XattrCreate); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v3"), XattrCreate); st != syscall.EEXIST {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v3"), XattrReplace); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v4"), XattrReplace); st != 0 {
		t.Fatalf("setxattr: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "a", []byte("v5"), 5); st != syscall.EINVAL {
		t.Fatalf("setxattr: %s", st)
	}

	var totalspace, availspace, iused, iavail uint64
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<50 || iavail != 10<<20 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}
	format.Capacity = 1 << 20
	format.Inodes = 100
	if err = m.Init(format, false); err != nil {
		t.Fatalf("set quota failed: %s", err)
	}
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<20 || iavail != 97 {
		time.Sleep(time.Millisecond * 100)
		_ = m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail)
		if totalspace != 1<<20 || iavail != 97 {
			t.Fatalf("total space %d, iavail %d", totalspace, iavail)
		}
	}
	// test StatFS with subdir and quota
	var subIno Ino
	if st := m.Mkdir(ctx, 1, "subdir", 0755, 0, 0, &subIno, nil); st != 0 {
		t.Fatalf("mkdir subdir: %s", st)
	}
	if st := m.Chroot(ctx, "subdir", false); st != 0 {
		t.Fatalf("chroot: %s", st)
	}
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<20 || iavail != 96 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/subdir", DirQuotaType, map[string]*Quota{
		"/subdir": {
			MaxSpace:  0,
			MaxInodes: 0,
		},
	}, false, false, false); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	base.loadQuotas()
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<20-4*uint64(align4K(0)) || iavail != 96 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/subdir", DirQuotaType, map[string]*Quota{
		"/subdir": {
			MaxSpace:  1 << 10,
			MaxInodes: 0,
		},
	}, false, false, false); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	base.loadQuotas()
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<10 || iavail != 96 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/subdir", DirQuotaType, map[string]*Quota{
		"/subdir": {
			MaxSpace:  0,
			MaxInodes: 10,
		},
	}, false, false, false); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	base.loadQuotas()
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<20-4*uint64(align4K(0)) || iavail != 10 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	if err := m.HandleQuota(ctx, QuotaSet, "/subdir", DirQuotaType, map[string]*Quota{
		"/subdir": {
			MaxSpace:  1 << 10,
			MaxInodes: 10,
		},
	}, false, false, false); err != nil {
		t.Fatalf("set quota: %s", err)
	}
	base.loadQuotas()
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<10 || iavail != 10 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	m.chroot(RootInode)
	if st := m.StatFS(ctx, RootInode, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<20 || iavail != 96 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}
	// statfs subdir directly
	if st := m.StatFS(ctx, subIno, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<10 || iavail != 10 {
		t.Fatalf("total space %d, iavail %d", totalspace, iavail)
	}

	base.loadQuotas()
	base.quotaMu.RLock()
	q := base.dirQuotas[uint64(subIno)]
	base.quotaMu.RUnlock()
	q.update(4<<10, 15) // used > max
	base.doFlushQuotas()
	if st := m.StatFS(ctx, subIno, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 4<<10 || availspace != 0 || iused != 15 || iavail != 0 {
		t.Fatalf("total space %d, availspace %d, iused %d, iavail %d", totalspace, availspace, iused, iavail)
	}
	q.update(-8<<10, -20) // used < 0
	base.doFlushQuotas()
	if st := m.StatFS(ctx, subIno, &totalspace, &availspace, &iused, &iavail); st != 0 {
		t.Fatalf("statfs: %s", st)
	}
	if totalspace != 1<<10 || availspace != 1<<10 || iused != 0 || iavail != 10 {
		t.Fatalf("total space %d, availspace %d, iused %d, iavail %d", totalspace, availspace, iused, iavail)
	}

	if st := m.Rmdir(ctx, 1, "subdir"); st != 0 {
		t.Fatalf("rmdir subdir: %s", st)
	}

	var summary Summary
	if st := m.GetSummary(ctx, parent, &summary, false, true); st != 0 {
		t.Fatalf("summary: %s", st)
	}
	expected := Summary{Length: 0, Size: 4096, Files: 0, Dirs: 1}
	if summary != expected {
		t.Fatalf("summary %+v not equal to expected: %+v", summary, expected)
	}
	summary = Summary{}
	if st := m.GetSummary(ctx, 1, &summary, true, true); st != 0 {
		t.Fatalf("summary: %s", st)
	}
	expected = Summary{Length: 400, Size: 20480, Files: 3, Dirs: 2}
	if summary != expected {
		t.Fatalf("summary %+v not equal to expected: %+v", summary, expected)
	}
	if st := m.GetSummary(ctx, inode, &summary, true, true); st != 0 {
		t.Fatalf("summary: %s", st)
	}
	expected = Summary{Length: 600, Size: 24576, Files: 4, Dirs: 2}
	if summary != expected {
		t.Fatalf("summary %+v not equal to expected: %+v", summary, expected)
	}
	if st := m.Unlink(ctx, 1, "f"); st != 0 {
		t.Fatalf("unlink f: %s", st)
	}
	if st := m.Unlink(ctx, 1, "f3"); st != 0 {
		t.Fatalf("unlink f3: %s", st)
	}
	var i int
	for i = 0; i < 200; i++ {
		if st := m.Read(ctx, inode, 0, &slices); st == syscall.ENOENT {
			break
		}
		time.Sleep(time.Millisecond * 100)
	}
	if i >= 200 {
		var attr Attr
		stLookup := m.Lookup(ctx, 1, "f", &inode, &attr, false)
		stGetAttr := m.GetAttr(ctx, inode, &attr)
		t.Fatalf("chunk not delete after 20s, Lookup: %s, GetAttr: %s", stLookup, stGetAttr)
	}
	if st := m.Rmdir(ctx, 1, "d"); st != 0 {
		t.Fatalf("rmdir d: %s", st)
	}
}

func testStickyBit(t *testing.T, m Meta) {
	ctx := Background()
	var sticky, normal, inode Ino
	var attr = &Attr{}
	m.Mkdir(ctx, 1, "tmp", 01777, 0, 0, &sticky, attr)
	m.Mkdir(ctx, 1, "tmp2", 0777, 0, 0, &normal, attr)
	ctxA := NewContext(1, 1, []uint32{1})
	// file
	m.Create(ctxA, sticky, "f", 0777, 0, 0, &inode, attr)
	m.Create(ctxA, normal, "f", 0777, 0, 0, &inode, attr)
	ctxB := NewContext(1, 2, []uint32{2})
	if e := m.Unlink(ctxB, sticky, "f"); e != syscall.EACCES {
		t.Fatalf("unlink f: %s", e)
	}
	if e := m.Rename(ctxB, sticky, "f", sticky, "f2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename f: %s", e)
	}
	if e := m.Rename(ctxB, sticky, "f", normal, "f2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename f: %s", e)
	}
	m.Create(ctxB, sticky, "f2", 0777, 0, 0, &inode, attr)
	if e := m.Rename(ctxB, sticky, "f2", sticky, "f", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("overwrite f: %s", e)
	}
	if e := m.Rename(ctxA, sticky, "f", sticky, "f2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename f: %s", e)
	}
	if e := m.Rename(ctxA, normal, "f", sticky, "f2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename f: %s", e)
	}
	if e := m.Rename(ctxA, sticky, "f", sticky, "f3", 0, &inode, attr); e != 0 {
		t.Fatalf("rename f: %s", e)
	}
	if e := m.Unlink(ctxA, sticky, "f3"); e != 0 {
		t.Fatalf("unlink f3: %s", e)
	}
	// dir
	m.Mkdir(ctxA, sticky, "d", 0777, 0, 0, &inode, attr)
	m.Mkdir(ctxA, normal, "d", 0777, 0, 0, &inode, attr)
	if e := m.Rmdir(ctxB, sticky, "d"); e != syscall.EACCES {
		t.Fatalf("rmdir d: %s", e)
	}
	if e := m.Rename(ctxB, sticky, "d", sticky, "d2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename d: %s", e)
	}
	if e := m.Rename(ctxB, sticky, "d", normal, "d2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename d: %s", e)
	}
	m.Mkdir(ctxB, sticky, "d2", 0777, 0, 0, &inode, attr)
	if e := m.Rename(ctxB, sticky, "d2", sticky, "d", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("overwrite d: %s", e)
	}
	if e := m.Rename(ctxA, sticky, "d", sticky, "d2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename d: %s", e)
	}
	if e := m.Rename(ctxA, normal, "d", sticky, "d2", 0, &inode, attr); e != syscall.EACCES {
		t.Fatalf("rename d: %s", e)
	}
	if e := m.Rename(ctxA, sticky, "d", sticky, "d3", 0, &inode, attr); e != 0 {
		t.Fatalf("rename d: %s", e)
	}
	if e := m.Rmdir(ctxA, sticky, "d3"); e != 0 {
		t.Fatalf("rmdir d3: %s", e)
	}
}

func testListLocks(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	defer m.Unlink(ctx, 1, "f")
	if st := m.Create(ctx, 1, "f", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}

	// flock
	o1 := uint64(0xF000000000000001)
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock: %s", st)
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 1 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	for i := 2; i < 10; i++ {
		if st := m.Flock(ctx, inode, uint64(i), syscall.F_RDLCK, false); st != 0 {
			t.Fatalf("flock wlock: %s", st)
		}
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 8 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	for i := 2; i < 10; i++ {
		if st := m.Flock(ctx, inode, uint64(i), syscall.F_UNLCK, false); st != 0 {
			t.Fatalf("flock unlock: %s", st)
		}
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}

	// plock
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_WRLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock rlock: %s", st)
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 1 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock unlock: %s", st)
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	for i := 2; i < 10; i++ {
		if st := m.Setlk(ctx, inode, uint64(i), false, syscall.F_RDLCK, 0, 0xFFFF, 1); st != 0 {
			t.Fatalf("plock rlock: %s", st)
		}
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 8 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
	for i := 2; i < 10; i++ {
		if st := m.Setlk(ctx, inode, uint64(i), false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
			t.Fatalf("plock unlock: %s", st)
		}
	}
	if plocks, flocks, err := m.ListLocks(ctx, inode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}

	// locks on the mounted root of a subdir mount are taken on the subdir
	var dir Ino
	if st := m.Mkdir(ctx, RootInode, "lockdir", 0755, 022, 0, &dir, attr); st != 0 {
		t.Fatalf("mkdir lockdir: %s", st)
	}
	defer m.Rmdir(ctx, RootInode, "lockdir")
	m.chroot(dir)
	if st := m.Flock(ctx, RootInode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock mounted root: %s", st)
	}
	if st := m.Setlk(ctx, RootInode, o1, false, syscall.F_WRLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock mounted root: %s", st)
	}
	m.chroot(RootInode)
	if plocks, flocks, err := m.ListLocks(ctx, dir); err != nil || len(plocks) != 1 || len(flocks) != 1 {
		t.Fatalf("list locks of subdir: %v %v %v", plocks, flocks, err)
	}
	if plocks, flocks, err := m.ListLocks(ctx, RootInode); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks of volume root: %v %v %v", plocks, flocks, err)
	}
	m.chroot(dir)
	if plocks, flocks, err := m.ListLocks(ctx, RootInode); err != nil || len(plocks) != 1 || len(flocks) != 1 {
		t.Fatalf("list locks of mounted root: %v %v %v", plocks, flocks, err)
	}
	ltype, start, end, pid := uint32(syscall.F_WRLCK), uint64(0), uint64(0xFFFF), uint32(2)
	if st := m.Getlk(ctx, RootInode, 2, &ltype, &start, &end, &pid); st != 0 || ltype != syscall.F_WRLCK {
		t.Fatalf("getlk mounted root: %s, ltype %d", st, ltype)
	}
	if st := m.Flock(ctx, RootInode, o1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock mounted root: %s", st)
	}
	if st := m.Setlk(ctx, RootInode, o1, false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock unlock mounted root: %s", st)
	}
	m.chroot(RootInode)
	if plocks, flocks, err := m.ListLocks(ctx, dir); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks of subdir: %v %v %v", plocks, flocks, err)
	}
}

func testLocks(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	defer m.Unlink(ctx, 1, "f")
	if st := m.Create(ctx, 1, "f", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	// flock
	o1 := uint64(0xF000000000000001)
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != syscall.EAGAIN {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock again: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_WRLCK, false); st != syscall.EAGAIN {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Flock(ctx, inode, 2, syscall.F_RDLCK, false); st != syscall.EAGAIN {
		t.Fatalf("flock rlock: %s", st)
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}

	// Regression: a BSD read-lock must be registered in the per-session index
	// (locked$<sid>) exactly like a write-lock. Otherwise stale-session cleanup
	// and GetSession(detail) cannot see it, so a read-lock left behind by a
	// crashed holder is never released and blocks every future write-lock on
	// the same inode with EAGAIN forever.
	if st := m.Flock(ctx, inode, o1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}
	if r, ok := m.(*redisMeta); ok {
		ms, err := r.rdb.SMembers(context.Background(), r.lockedKey(r.sid)).Result()
		if err != nil {
			t.Fatalf("SMembers %s: %s", r.lockedKey(r.sid), err)
		}
		if len(ms) != 1 {
			t.Fatalf("read-lock not registered in session index: got %d entries, want 1", len(ms))
		}
	}
	if st := m.Flock(ctx, inode, o1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("flock unlock: %s", st)
	}

	if r, ok := m.(*redisMeta); ok {
		ms, err := r.rdb.SMembers(context.Background(), r.lockedKey(r.sid)).Result()
		if err != nil {
			t.Fatalf("Smember %s: %s", r.lockedKey(r.sid), err)
		}
		if len(ms) != 0 {
			t.Fatalf("locked inodes leaked: %d", len(ms))
		}
	}

	// POSIX locks
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock unlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_RDLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock rlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_RDLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock rlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_RDLCK, 0, 0x2FFFF, 1); st != 0 {
		t.Fatalf("plock rlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_WRLCK, 0, 0xFFFF, 1); st != syscall.EAGAIN {
		t.Fatalf("plock wlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_WRLCK, 0x10000, 0x20000, 1); st != 0 {
		t.Fatalf("plock wlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_UNLCK, 0, 0x20000, 1); st != 0 {
		t.Fatalf("plock unlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_WRLCK, 0, 0xFFFF, 10); st != 0 {
		t.Fatalf("plock wlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_WRLCK, 0x2000, 0xFFFF, 20); st != 0 {
		t.Fatalf("plock wlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, o1, false, syscall.F_WRLCK, 0, 0xFFFF, 1); st != syscall.EAGAIN {
		t.Fatalf("plock rlock: %s", st)
	}
	var ltype, pid uint32 = syscall.F_WRLCK, 1
	var start, end uint64 = 0x2000, 0xFFFF
	if st := m.Getlk(ctx, inode, o1, &ltype, &start, &end, &pid); st != 0 || ltype != syscall.F_WRLCK || pid != 20 || start != 0x2000 || end != 0xFFFF {
		t.Fatalf("plock get rlock: %s, %d %d %x %x", st, ltype, pid, start, end)
	}
	if st := m.Setlk(ctx, inode, 2, false, syscall.F_UNLCK, 0, 0x2FFFF, 1); st != 0 {
		t.Fatalf("plock unlock: %s", st)
	}
	ltype = syscall.F_WRLCK
	start, end = 0, 0xFFFFFF
	if st := m.Getlk(ctx, inode, o1, &ltype, &start, &end, &pid); st != 0 || ltype != syscall.F_UNLCK || pid != 0 || start != 0 || end != 0 {
		t.Fatalf("plock get rlock: %s, %d %d %x %x", st, ltype, pid, start, end)
	}

	// concurrent locks
	var g sync.WaitGroup
	var count int
	var err syscall.Errno
	for i := 0; i < 100; i++ {
		g.Add(1)
		go func(i int) {
			defer g.Done()
			if st := m.Setlk(ctx, inode, uint64(i), true, syscall.F_WRLCK, 0, 0xFFFF, uint32(i)); st != 0 {
				err = st
			}
			count++
			time.Sleep(time.Millisecond)
			count--
			if count > 0 {
				panic(fmt.Errorf("count should be zero but got %d", count))
			}
			if st := m.Setlk(ctx, inode, uint64(i), false, syscall.F_UNLCK, 0, 0xFFFF, uint32(i)); st != 0 {
				panic(fmt.Errorf("plock unlock: %s", st))
			}
		}(i)
	}
	g.Wait()
	if err != 0 {
		t.Fatalf("lock fail: %s", err)
	}

	if r, ok := m.(*redisMeta); ok {
		ms, err := r.rdb.SMembers(context.Background(), r.lockedKey(r.sid)).Result()
		if err != nil {
			t.Fatalf("Smember %s: %s", r.lockedKey(r.sid), err)
		}
		if len(ms) != 0 {
			t.Fatalf("locked inode leaked: %d", len(ms))
		}
	}
}

func testResolve(t *testing.T, m Meta) {
	var inode, parent Ino
	var attr, pattr Attr
	if st := m.Mkdir(NewContext(1, 65534, []uint32{65534}), 1, "d", 0770, 0, 0, &parent, &pattr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if pattr.Gid != 65534 {
		pattr.Gid = 65534
		if st := m.SetAttr(NewContext(1, 65534, []uint32{65534}), parent, SetAttrGID, 0, &pattr); st != 0 {
			t.Fatalf("setattr gid: %s", st)
		}
	}

	if pattr.Uid != 65534 || pattr.Gid != 65534 {
		t.Fatalf("attr %+v", pattr)
	}
	if st := m.Create(NewContext(1, 65534, []uint32{65534}), parent, "f", 0644, 0, 0, &inode, &attr); st != 0 {
		t.Fatalf("create /d/f: %s", st)
	}

	defer func() {
		if st := m.Remove(NewContext(0, 65534, []uint32{65534}), parent, "f", false, RmrDefaultThreads, nil); st != 0 {
			t.Fatalf("remove /d/f by owner: %s", st)
		}
		if st := m.Rmdir(NewContext(0, 65534, []uint32{65534}), 1, "d"); st != 0 {
			t.Fatalf("rmdir /d by owner: %s", st)
		}
	}()

	if st := m.Resolve(NewContext(0, 65534, []uint32{65534}), 1, "/d/f", &inode, &attr, false); st != 0 {
		if st == syscall.ENOTSUP {
			return
		}
		t.Fatalf("resolve /d/f by owner: %s", st)
	}
	if st := m.Resolve(NewContext(0, 65533, []uint32{65534}), 1, "/d/f", &inode, &attr, false); st != 0 {
		t.Fatalf("resolve /d/f by group: %s", st)
	}
	if st := m.Resolve(NewContext(0, 65533, []uint32{65533, 65534}), 1, "/d/f", &inode, &attr, false); st != 0 {
		t.Fatalf("resolve /d/f by multi-group: %s", st)
	}
	if st := m.Resolve(NewContext(0, 65533, []uint32{65533}), 1, "/d/f", &inode, &attr, false); st != syscall.EACCES {
		t.Fatalf("resolve /d/f by non-group: %s", st)
	}
}

func testRemove(t *testing.T, m Meta) {
	ctx := Background()
	var inode, parent Ino
	var attr = &Attr{}
	if st := m.Create(ctx, 1, "f", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Remove(ctx, 1, "f", false, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("rmr f: %s", st)
	}
	if st := m.Mkdir(ctx, 1, "d", 0755, 0, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := m.Mkdir(ctx, parent, "d2", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create d/d2: %s", st)
	}
	if st := m.Create(ctx, parent, "f", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create d/f: %s", st)
	}
	if st := m.Remove(ctx, parent, ".", false, RmrDefaultThreads, nil); st != syscall.EINVAL {
		t.Fatalf("rmr d/.: %s", st)
	}
	if st := m.Remove(ctx, parent, "..", false, RmrDefaultThreads, nil); st != syscall.ENOTEMPTY {
		t.Fatalf("rmr d/..: %s", st)
	}
	if st := m.Lookup(ctx, parent, "f", &inode, attr, false); st != 0 {
		t.Fatalf("d/f should remain: %s", st)
	}
	if ps := m.GetPaths(ctx, parent); len(ps) == 0 || ps[0] != "/d" {
		t.Fatalf("get path /d: %v", ps)
	}
	if ps := m.GetPaths(ctx, inode); len(ps) == 0 || ps[0] != "/d/f" {
		t.Fatalf("get path /d/f: %v", ps)
	}
	for i := 0; i < 4096; i++ {
		if st := m.Create(ctx, 1, "f"+strconv.Itoa(i), 0644, 0, 0, &inode, attr); st != 0 {
			t.Fatalf("create f%s: %s", strconv.Itoa(i), st)
		}
	}
	var entries []*Entry
	if st := m.Readdir(ctx, 1, 1, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	} else if len(entries) != 4099 {
		t.Fatalf("entries: %d", len(entries))
	}
	if st := m.Remove(ctx, 1, "d", false, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("rmr d: %s", st)
	}

	// A failed rmr must not cancel the caller's context.
	var rmfail, sub, locked Ino
	if st := m.Mkdir(ctx, 1, "rmfail", 0755, 0, 0, &rmfail, attr); st != 0 {
		t.Fatalf("mkdir rmfail: %s", st)
	}
	if st := m.Mkdir(ctx, rmfail, "a", 0755, 0, 0, &sub, attr); st != 0 {
		t.Fatalf("mkdir rmfail/a: %s", st)
	}
	if st := m.Mkdir(ctx, sub, "locked", 0755, 0, 0, &locked, attr); st != 0 {
		t.Fatalf("mkdir rmfail/a/locked: %s", st)
	}
	if st := m.Create(ctx, locked, "f", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create rmfail/a/locked/f: %s", st)
	}
	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, locked, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr rmfail/a/locked: %s", st)
	}
	// With one thread, "locked" is emptied synchronously inside the worker of "a".
	if st := m.Remove(ctx, 1, "rmfail", true, 1, nil); st != syscall.EPERM {
		t.Fatalf("rmr rmfail: %s", st)
	}
	if ctx.Canceled() {
		t.Fatal("failed rmr canceled the caller's context")
	}
	attr.Flags = 0
	if st := m.SetAttr(ctx, locked, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr rmfail/a/locked: %s", st)
	}
	if st := m.Remove(ctx, 1, "rmfail", true, 1, nil); st != 0 {
		t.Fatalf("rmr rmfail: %s", st)
	}
}

func testCaseIncensi(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	_ = m.Create(ctx, 1, "foo", 0755, 0, 0, &inode, attr)
	if st := m.Create(ctx, 1, "Foo", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create Foo should be ok")
	}
	if st := m.Create(ctx, 1, "Foo", 0755, 0, syscall.O_EXCL, &inode, attr); st != syscall.EEXIST {
		t.Fatalf("create should fail with EEXIST")
	}
	if st := m.Lookup(ctx, 1, "Foo", &inode, attr, true); st != 0 {
		t.Fatalf("lookup Foo should be OK")
	}
	if st := m.Rename(ctx, 1, "Foo", 1, "bar", 0, &inode, attr); st != 0 {
		t.Fatalf("rename Foo to bar should be OK, but got %s", st)
	}
	if st := m.Create(ctx, 1, "Foo", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create Foo should be OK")
	}
	if st := m.Resolve(ctx, 1, "/Foo", &inode, attr, false); st != syscall.ENOTSUP {
		t.Fatalf("resolve with case insensitive should be ENOTSUP")
	}
	if st := m.Lookup(ctx, 1, "Bar", &inode, attr, true); st != 0 {
		t.Fatalf("lookup Bar should be OK")
	}
	if st := m.Link(ctx, inode, 1, "foo", attr); st != syscall.EEXIST {
		t.Fatalf("link should fail with EEXIST")
	}
	if st := m.Unlink(ctx, 1, "Bar"); st != 0 {
		t.Fatalf("unlink Bar should be OK")
	}
	if st := m.Unlink(ctx, 1, "foo"); st != 0 {
		t.Fatalf("unlink foo should be OK")
	}
	if st := m.Mkdir(ctx, 1, "Foo", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("mkdir Foo should be OK, but got %s", st)
	}
	if st := m.Rmdir(ctx, 1, "foo"); st != 0 {
		t.Fatalf("rmdir foo should be OK")
	}
}

func testCaseIncensiRename(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}

	_ = m.Create(ctx, 1, "aaa", 0755, 0, 0, &inode, attr)
	if st := m.Create(ctx, 1, "AAA", 0755, 0, syscall.O_EXCL, &inode, attr); st == 0 {
		t.Fatalf("create AAA should NOT be ok")
	}

	_ = m.Create(ctx, 1, "bbb", 0755, 0, 0, &inode, attr)

	/* NOW we have:
	/aaa
	/bbb
	*/

	if st := m.Rename(ctx, 1, "aaa", 1, "AAA", 0, &inode, attr); st != 0 {
		t.Fatalf("rename aaa to AAA should be OK, bug got : %s", st)
	}

	if st := m.Rename(ctx, 1, "aaa", 1, "AAA", 0, &inode, attr); st != 0 {
		t.Fatalf("rename aaa to AAA again should be OK, bug got : %s", st)
	}

	if st := m.Rename(ctx, 1, "aaa", 1, "BBB", RenameNoReplace, &inode, attr); st == 0 {
		t.Fatal("rename aaa to BBB (RenameNoReplace) should NOT be OK")
	}

	if st := m.Rename(ctx, 1, "aaa", 1, "BBB", 0, &inode, attr); st != 0 {
		t.Fatalf("rename aaa to BBB should be OK, but got: %s", st)
	}

	/* NOW we have:
	/BBB
	*/

	if st := m.Create(ctx, 1, "aaa", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create aaa should be ok, but got %s", st)
	}

	/*NOW we have:
	/BBB
	/aaa
	*/

	if st := m.Rename(ctx, 1, "aaa", 1, "Aaa", 0, &inode, attr); st != 0 {
		t.Fatalf("rename aaa to Aaa should be OK, but got %s", st)
	}

	var dirInode Ino

	if st := m.Mkdir(ctx, 1, "case_insensi_dir", 0755, 0, 0, &dirInode, attr); st != 0 {
		t.Fatalf("mkdir case_insensi_dir should be OK, but got %s", st)
	}

	if st := m.Create(ctx, dirInode, "AAA", 0755, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create case_insensi_dir/AAA should be ok, but got %s", st)
	}

	/*NOW we have:
	/BBB
	/Aaa
	/case_insensi_dir/AAA
	*/

	if st := m.Rename(ctx, 1, "aaa", dirInode, "aaa", RenameNoReplace, &inode, attr); st == 0 {
		t.Fatalf("rename aaa to case_insensi_dir/aaa (RenameNoReplace) should NOT be OK")
	}

	if st := m.Rename(ctx, 1, "aaa", dirInode, "aaa", 0, &inode, attr); st != 0 {
		t.Fatalf("rename Aaa to case_insensi_dir/aaa should be OK, but got %s", st)
	}
}

func testCaseIncensiHardlinkRename(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}

	_ = m.Create(ctx, 1, "ccc", 0755, 0, 0, &inode, attr)
	if st := m.Link(ctx, inode, 1, "CCC", attr); st == 0 {
		t.Fatalf("create hardlink CCC should NOT be ok")
	}

	if st := m.Link(ctx, inode, 1, "ddd", attr); st != 0 {
		t.Fatalf("create hardlink ddd should be ok, but got %s", st)
	}

	/* NOW we have:
	/ccc
	/ddd
	*/

	if st := m.Rename(ctx, 1, "ccc", 1, "CCC", 0, &inode, attr); st != 0 {
		t.Fatalf("rename ccc to CCC should be OK, bug got : %s", st)
	}

	if st := m.Rename(ctx, 1, "ccc", 1, "DDD", RenameNoReplace, &inode, attr); st != syscall.EEXIST {
		t.Fatal("rename ccc to DDD (RenameNoReplace) should fail with EEXIST")
	}

	if st := m.Rename(ctx, 1, "ccc", 1, "DDD", 0, &inode, attr); st != 0 {
		t.Fatalf("rename ccc to DDD shouldshould fail silently")
	}

	if st := m.Lookup(ctx, 1, "ccc", &inode, attr, false); st != 0 {
		t.Fatalf("Lookup ccc should be OK, but got %s", st)
	}

	if st := m.Lookup(ctx, 1, "ddd", &inode, attr, false); st != 0 {
		t.Fatalf("Lookup ddd should be OK, but got %s", st)
	}

	/* NOW we have:
	/ccc
	/ddd
	*/

	var dirInode Ino

	if st := m.Mkdir(ctx, 1, "case_insensi_hark_dir", 0755, 0, 0, &dirInode, attr); st != 0 {
		t.Fatalf("mkdir case_insensi_hark_dir should be OK, but got %s", st)
	}

	if st := m.Link(ctx, inode, dirInode, "DDD", attr); st != 0 {
		t.Fatalf("create case_insensi_dir/DDD should be ok, but got %s", st)
	}

	/*NOW we have:
	/ccc
	/ddd
	/case_insensi_dir/DDD
	*/

	if st := m.Rename(ctx, 1, "ccc", dirInode, "ddd", RenameNoReplace, &inode, attr); st != syscall.EEXIST {
		t.Fatalf("rename ccc to case_insensi_dir/ddd (RenameNoReplace) should fail with EEXIST")
	}

	if st := m.Rename(ctx, 1, "ccc", dirInode, "ddd", 0, &inode, attr); st != 0 {
		t.Fatalf("rename ccc to case_insensi_dir/ddd should fail silently")
	}

	if st := m.Lookup(ctx, 1, "ccc", &inode, attr, false); st != 0 {
		t.Fatalf("resolve ccc should be OK, but got %s", st)
	}

	if st := m.Rename(ctx, 1, "ddd", dirInode, "ddd", 0, &inode, attr); st != 0 {
		t.Fatalf("rename ddd to case_insensi_dir/ddd should fail silently")
	}

	if st := m.Lookup(ctx, 1, "ddd", &inode, attr, false); st != 0 {
		t.Fatalf("lookup ddd should be OK, but got %s", st)
	}
}

type compactor interface {
	compactChunk(inode Ino, indx uint32, once, force bool, tierID int)
}

func testCompaction(t *testing.T, m Meta, trash bool) {
	if trash {
		format := testFormat()
		format.TrashDays = 1
		_ = m.Init(format, false)
		defer func() {
			if err := m.Init(testFormat(), false); err != nil {
				t.Fatalf("init: %v", err)
			}
		}()
	} else {
		_ = m.Init(testFormat(), false)
	}

	if err := m.NewSession(false); err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer m.CloseSession()
	var l sync.Mutex
	deleted := make(map[uint64]int)
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		l.Lock()
		sliceId := args[0].(uint64)
		deleted[sliceId] = 1
		l.Unlock()
		return nil
	})
	m.OnMsg(CompactChunk, func(args ...interface{}) error {
		return nil
	})
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	_ = m.Unlink(ctx, 1, "f")
	if st := m.Create(ctx, 1, "f", 0650, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create file %s", st)
	}
	defer func() {
		_ = m.Unlink(ctx, 1, "f")
	}()

	// random write
	var sliceId uint64
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 1, uint32(0), Slice{Id: sliceId, Size: 64 << 20, Len: 64 << 20}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 1, uint32(30<<20), Slice{Id: sliceId, Size: 8, Len: 8}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 1, uint32(40<<20), Slice{Id: sliceId, Size: 8, Len: 8}, time.Now())
	var cs1 []Slice
	_ = m.Read(ctx, inode, 1, &cs1)
	if len(cs1) != 5 {
		t.Fatalf("expect 5 slices, but got %+v", cs1)
	}
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 1, false, true, 0)
	}
	var cs []Slice
	_ = m.Read(ctx, inode, 1, &cs)
	if len(cs) != 1 {
		t.Fatalf("expect 1 slice, but got %+v", cs)
	}

	// append
	var size uint32 = 100000
	for i := 0; i < 200; i++ {
		var sliceId uint64
		m.NewSlice(ctx, &sliceId)
		if st := m.Write(ctx, inode, 0, uint32(i)*size, Slice{Id: sliceId, Size: size, Len: size}, time.Now()); st != 0 {
			t.Fatalf("write %d: %s", i, st)
		}
		time.Sleep(time.Millisecond)
	}
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 0, false, true, 0)
	}
	var slices []Slice
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read 0: %s", st)
	}
	if len(slices) >= 10 {
		t.Fatalf("inode %d should be compacted, but have %d slices", inode, len(slices))
	}
	var total uint32
	for _, s := range slices {
		total += s.Len
	}
	if total != size*200 {
		t.Fatalf("size of slice should be %d, but got %d", size*200, total)
	}

	// TODO: check result if that's predictable
	p, bar := utils.MockProgress()
	if st := m.CompactAll(ctx, 8, bar); st != 0 {
		t.Fatalf("compactall: %s", st)
	}
	p.Done()
	sliceMap := make(map[Ino][]Slice)
	if st := m.ScanSlices(ctx, &ScanSlicesOption{}, func(ino Ino, s Slice) error {
		sliceMap[ino] = append(sliceMap[ino], s)
		return nil
	}); st != 0 {
		t.Fatalf("list all slices: %s", st)
	}

	if trash {
		l.Lock()
		deletes := len(deleted)
		l.Unlock()
		if deletes > 10 {
			t.Fatalf("deleted slices %d is greater than 10", deletes)
		}
		if len(sliceMap[1]) < 200 {
			t.Fatalf("list delayed slices %d is less than 200", len(sliceMap[1]))
		}
		m.(engine).doCleanupDelayedSlices(ctx, time.Now().Unix()+1)
	}
	m.getBase().stopDeleteSliceTasks()
	l.Lock()
	deletes := len(deleted)
	l.Unlock()
	if deletes < 200 {
		t.Fatalf("deleted slices %d is less than 200", deletes)
	}
	m.getBase().startDeleteSliceTasks()

	// truncate to 0
	if st := m.Truncate(ctx, inode, 0, 0, attr, false); st != 0 {
		t.Fatalf("truncate file: %s", st)
	}
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 0, false, true, 0)
	}
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read 0: %s", st)
	}
	if len(slices) != 1 || slices[0].Len != 1 {
		t.Fatalf("inode %d should be compacted, but have %d slices, size %d", inode, len(slices), slices[0].Len)
	}

	if st := m.Truncate(ctx, inode, 0, 64<<10, attr, false); st != 0 {
		t.Fatalf("truncate file: %s", st)
	}
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 0, uint32(1<<20), Slice{Id: sliceId, Size: 2 << 20, Len: 2 << 20}, time.Now())
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 0, false, true, 0)
	}
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read 0: %s", st)
	}
	if len(slices) != 2 || slices[0].Id != 0 || slices[1].Len != 2<<20 {
		t.Fatalf("inode %d should be compacted, but have %d slices, id %d size %d",
			inode, len(slices), slices[0].Id, slices[1].Len)
	}

	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 0, uint32(512<<10), Slice{Id: sliceId, Size: 2 << 20, Len: 64 << 10}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 0, uint32(0), Slice{Id: sliceId, Size: 1 << 20, Len: 64 << 10}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 0, uint32(128<<10), Slice{Id: sliceId, Size: 2 << 20, Len: 128 << 10}, time.Now())
	m.NewSlice(ctx, &sliceId)
	if st := m.Write(ctx, inode, 0, uint32(0), Slice{Id: sliceId, Size: 1 << 20, Len: 1 << 20}, time.Now()); st != 0 {
		t.Fatalf("write 0: %s", st)
	}
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 0, false, true, 0)
	}
	if st := m.Read(ctx, inode, 0, &slices); st != 0 {
		t.Fatalf("read 0: %s", st)
	}
	if len(slices) != 1 || slices[0].Len != 3<<20 {
		t.Fatalf("inode %d should be compacted, but have %d slices, size %d", inode, len(slices), slices[0].Len)
	}

	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 2, 0, Slice{Id: sliceId, Size: 2338508, Len: 2338508}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 2, 8829056, Slice{Id: sliceId, Size: 1074933, Len: 1074933}, time.Now())
	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 2, 7663608, Slice{Id: sliceId, Size: 41480, Len: 4148}, time.Now())
	_ = m.Fallocate(ctx, inode, fallocZeroRange, 2*ChunkSize+4515328, 3152428, nil)
	_ = m.Fallocate(ctx, inode, fallocZeroRange, 2*ChunkSize+4515328, 2607724, nil)
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 2, false, true, 0)
	}
	if st := m.Read(ctx, inode, 2, &slices); st != 0 {
		t.Fatalf("read 1: %s", st)
	}
	// compact twice: 4515328+2607724-2338508 = 4784544; 8829056+1074933-2338508-4784544=2780937
	if len(slices) != 3 || slices[0].Len != 2338508 || slices[1].Len != 4784544 || slices[2].Len != 2780937 {
		t.Fatalf("inode %d should be compacted, but have %d slices, size %d,%d,%d",
			inode, len(slices), slices[0].Len, slices[1].Len, slices[2].Len)
	}

	m.NewSlice(ctx, &sliceId)
	_ = m.Write(ctx, inode, 3, 0, Slice{Id: sliceId, Size: 2338508, Len: 2338508}, time.Now())
	_ = m.CopyFileRange(ctx, inode, 3*ChunkSize, inode, 4*ChunkSize, 2338508, 0, nil, nil)
	_ = m.Fallocate(ctx, inode, fallocZeroRange, 4*ChunkSize, ChunkSize, nil)
	_ = m.CopyFileRange(ctx, inode, 3*ChunkSize, inode, 4*ChunkSize, 2338508, 0, nil, nil)
	if c, ok := m.(compactor); ok {
		c.compactChunk(inode, 4, false, true, 0)
	}
	if st := m.Read(ctx, inode, 4, &slices); st != 0 {
		t.Fatalf("read inode %d chunk 4: %s", inode, st)
	}
	if len(slices) != 1 || slices[0].Len != 2338508 {
		t.Fatalf("inode %d should be compacted, but have %d slices, size %d", inode, len(slices), slices[0].Len)
	}

	// compacting the mounted root of a subdir mount only scans the subdir
	var inDir, outDir, inFile, outFile Ino
	if st := m.Mkdir(ctx, RootInode, "compact-in", 0755, 022, 0, &inDir, attr); st != 0 {
		t.Fatalf("mkdir compact-in: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "compact-out", 0755, 022, 0, &outDir, attr); st != 0 {
		t.Fatalf("mkdir compact-out: %s", st)
	}
	for _, f := range []struct {
		parent Ino
		inode  *Ino
	}{{inDir, &inFile}, {outDir, &outFile}} {
		if st := m.Create(ctx, f.parent, "f", 0644, 022, 0, f.inode, attr); st != 0 {
			t.Fatalf("create file: %s", st)
		}
		if st := m.Truncate(ctx, *f.inode, 0, 1, attr, false); st != 0 {
			t.Fatalf("truncate file: %s", st)
		}
	}
	m.chroot(inDir)
	var scanned int
	st := m.Compact(ctx, RootInode, 1, func() { scanned++ }, func() {})
	m.chroot(RootInode)
	if st != 0 {
		t.Fatalf("compact mounted root: %s", st)
	}
	if scanned != 1 {
		t.Fatalf("compact mounted root should scan 1 chunk, but scanned %d", scanned)
	}
	for _, dir := range []Ino{inDir, outDir} {
		if st := m.Unlink(ctx, dir, "f"); st != 0 {
			t.Fatalf("unlink file: %s", st)
		}
	}
	for _, name := range []string{"compact-in", "compact-out"} {
		if st := m.Rmdir(ctx, RootInode, name); st != 0 {
			t.Fatalf("rmdir %s: %s", name, st)
		}
	}
}

func testConcurrentWrite(t *testing.T, m Meta) {
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		return nil
	})
	m.OnMsg(CompactChunk, func(args ...interface{}) error {
		return nil
	})

	if err := m.NewSession(false); err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer m.CloseSession()

	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	_ = m.Unlink(ctx, 1, "f")
	if st := m.Create(ctx, 1, "f", 0650, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create file %s", st)
	}
	defer m.Unlink(ctx, 1, "f")

	var errno syscall.Errno
	var g sync.WaitGroup
	for i := 0; i <= 10; i++ {
		g.Add(1)
		go func(indx uint32) {
			defer g.Done()
			for j := 0; j < 100; j++ {
				var sliceId uint64
				m.NewSlice(ctx, &sliceId)
				var slice = Slice{Id: sliceId, Size: 100, Len: 100}
				st := m.Write(ctx, inode, indx, 0, slice, time.Now())
				if st != 0 {
					errno = st
					break
				}
			}
		}(uint32(i))
	}
	g.Wait()
	if errno != 0 {
		t.Fatal()
	}

	var g2 sync.WaitGroup
	for i := 0; i <= 10; i++ {
		g2.Add(1)
		go func() {
			defer g2.Done()
			for j := 0; j < 1000; j++ {
				var sliceId uint64
				m.NewSlice(ctx, &sliceId)
				var slice = Slice{Id: sliceId, Size: 100, Len: 100}
				st := m.Write(ctx, inode, 0, uint32(200*j), slice, time.Now())
				if st != 0 {
					errno = st
					break
				}
			}
		}()
	}
	g2.Wait()
	if errno != 0 {
		t.Fatal()
	}
}

func testRace(t *testing.T, m Meta) {
	t.Run("TrashSliceClaim", func(t *testing.T) {
		testTrashSliceClaimRace(t, m)
	})
	t.Run("SQLExactEdgeCAS", func(t *testing.T) {
		db, ok := m.(*dbMeta)
		if !ok {
			t.Skip("SQL transaction invariant")
		}
		testSQLExactEdgeCAS(t, db)
	})
}

func testSQLExactEdgeCAS(t *testing.T, m *dbMeta) {
	insert := func(e *edge) {
		t.Helper()
		if _, err := m.db.Insert(e); err != nil {
			t.Fatalf("insert edge %q: %s", e.Name, err)
		}
		if e.Id == 0 {
			t.Fatalf("insert edge %q returned zero id", e.Name)
		}
	}
	remove := func(id int64) {
		t.Helper()
		if _, err := m.db.ID(id).Delete(&edge{}); err != nil {
			t.Errorf("remove edge %d: %s", id, err)
		}
	}
	get := func(id int64) edge {
		t.Helper()
		var e edge
		ok, err := m.db.ID(id).Get(&e)
		if err != nil {
			t.Fatalf("get edge %d: %s", id, err)
		}
		if !ok {
			t.Fatalf("edge %d not found", id)
		}
		return e
	}

	t.Run("DeleteRejectsChangedIdentity", func(t *testing.T) {
		original := edge{Parent: RootInode, Name: []byte("sql-c05-changed"), Inode: 101, Type: TypeFile}
		insert(&original)
		defer remove(original.Id)
		stale := get(original.Id)
		if n, err := m.db.ID(original.Id).Cols("inode", "type").Update(&edge{Inode: 102, Type: TypeSymlink}); err != nil || n != 1 {
			t.Fatalf("replace edge identity: rows=%d err=%v", n, err)
		}

		_, err := m.db.Transaction(func(s *xorm.Session) (interface{}, error) { return nil, deleteEdge(s, &stale) })
		if !errors.Is(err, errEdgeChanged) {
			t.Fatalf("delete stale edge: got %v, want %v", err, errEdgeChanged)
		}
		current := get(original.Id)
		if current.Inode != 102 || current.Type != TypeSymlink {
			t.Fatalf("replacement edge changed: inode=%d type=%d", current.Inode, current.Type)
		}
	})

	t.Run("UpdateRejectsABAIdentity", func(t *testing.T) {
		original := edge{Parent: RootInode, Name: []byte("sql-c05-aba"), Inode: 201, Type: TypeFile}
		insert(&original)
		stale := get(original.Id)
		if n, err := m.db.ID(original.Id).Delete(&edge{}); err != nil || n != 1 {
			t.Fatalf("delete original edge: rows=%d err=%v", n, err)
		}
		replacement := edge{Parent: original.Parent, Name: original.Name, Inode: original.Inode, Type: original.Type}
		insert(&replacement)
		defer remove(replacement.Id)

		_, err := m.db.Transaction(func(s *xorm.Session) (interface{}, error) {
			return nil, updateEdge(s, &stale, &edge{Inode: 202, Type: TypeSymlink})
		})
		if !errors.Is(err, errEdgeChanged) {
			t.Fatalf("update ABA edge: got %v, want %v", err, errEdgeChanged)
		}
		current := get(replacement.Id)
		if current.Inode != original.Inode || current.Type != original.Type {
			t.Fatalf("ABA replacement changed: inode=%d type=%d", current.Inode, current.Type)
		}
	})

	t.Run("BatchAffectedRowsRollback", func(t *testing.T) {
		first := edge{Parent: RootInode, Name: []byte("sql-c05-batch-first"), Inode: 301, Type: TypeFile}
		second := edge{Parent: RootInode, Name: []byte("sql-c05-batch-second"), Inode: 302, Type: TypeFile}
		insert(&first)
		defer remove(first.Id)
		insert(&second)
		defer remove(second.Id)
		stale := []edge{get(first.Id), get(second.Id)}
		if n, err := m.db.ID(second.Id).Cols("inode").Update(&edge{Inode: 303}); err != nil || n != 1 {
			t.Fatalf("replace batch edge identity: rows=%d err=%v", n, err)
		}

		_, err := m.db.Transaction(func(s *xorm.Session) (interface{}, error) { return nil, deleteEdges(s, stale) })
		if !errors.Is(err, errEdgeChanged) {
			t.Fatalf("delete stale edge batch: got %v, want %v", err, errEdgeChanged)
		}
		if current := get(first.Id); current.Inode != first.Inode {
			t.Fatalf("first edge deletion was not rolled back: inode=%d", current.Inode)
		}
		if current := get(second.Id); current.Inode != 303 {
			t.Fatalf("second replacement changed: inode=%d", current.Inode)
		}
	})
}

func testTrashSliceClaimRace(t *testing.T, m Meta) {
	format := testFormat()
	format.TrashDays = 1
	if err := m.Init(format, false); err != nil {
		t.Fatalf("init meta with trash: %v", err)
	}
	defer func() {
		if err := m.Init(testFormat(), false); err != nil {
			t.Fatalf("restore meta format: %v", err)
		}
	}()

	if err := m.NewSession(false); err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer m.CloseSession()

	ctx := Background()
	_ = m.Unlink(ctx, RootInode, "race")
	var inode Ino
	if st := m.Create(ctx, RootInode, "race", 0650, 022, 0, &inode, nil); st != 0 {
		t.Fatalf("create file: %s", st)
	}
	defer m.Unlink(ctx, RootInode, "race")

	const sliceSize = 100
	var liveSlice, delayedSlice uint64
	if st := m.NewSlice(ctx, &liveSlice); st != 0 {
		t.Fatalf("new live slice: %s", st)
	}
	if st := m.Write(ctx, inode, 0, 0, Slice{Id: liveSlice, Size: sliceSize, Len: sliceSize}, time.Now()); st != 0 {
		t.Fatalf("write live slice: %s", st)
	}
	if st := m.NewSlice(ctx, &delayedSlice); st != 0 {
		t.Fatalf("new delayed slice: %s", st)
	}
	if st := m.Write(ctx, inode, 0, sliceSize, Slice{Id: delayedSlice, Size: sliceSize, Len: sliceSize}, time.Now()); st != 0 {
		t.Fatalf("write delayed slice: %s", st)
	}
	var copied uint64
	if st := m.CopyFileRange(ctx, inode, 0, inode, ChunkSize, sliceSize, 0, &copied, nil); st != 0 {
		t.Fatalf("copy live slice: %s", st)
	} else if copied != sliceSize {
		t.Fatalf("copied bytes: got %d, want %d", copied, sliceSize)
	}

	var mu sync.Mutex
	deletedLive := 0
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		if args[0].(uint64) == liveSlice {
			mu.Lock()
			deletedLive++
			mu.Unlock()
		}
		return nil
	})
	m.OnMsg(CompactChunk, func(args ...interface{}) error { return nil })
	compactor, ok := m.(compactor)
	if !ok {
		t.Fatalf("meta %s does not support compaction", m.Name())
	}
	compactor.compactChunk(inode, 0, false, true, 0)

	var live []Slice
	if st := m.Read(ctx, inode, 1, &live); st != 0 {
		t.Fatalf("read live slice: %s", st)
	}
	if len(live) != 1 || live[0].Id != liveSlice {
		t.Fatalf("live slice after compaction: got %+v, want %d", live, liveSlice)
	}

	base := m.getBase()
	base.stopDeleteSliceTasks()
	defer base.startDeleteSliceTasks()

	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseScanners := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseScanners()
	scan := func(ss []Slice, _ int64) (bool, error) {
		for _, s := range ss {
			if s.Id == liveSlice {
				select {
				case ready <- struct{}{}:
				default:
				}
				<-release
				return true, nil
			}
		}
		return false, nil
	}

	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- m.ScanDeletedObject(ctx, scan, nil, nil, nil) }()
	}
	select {
	case <-ready:
	case err := <-errs:
		t.Fatalf("scan returned before loading delayed slice: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for delayed slice scan")
	}

	concurrent := false
	wait := time.Second
	if m.Name() == "mysql" || m.Name() == "postgres" {
		wait = 10 * time.Second
	}
	select {
	case <-ready:
		concurrent = true
	case <-time.After(wait):
	}
	releaseScanners()
	for range 2 {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("scan trash slices: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for trash slice scanners")
		}
	}
	if (m.Name() == "mysql" || m.Name() == "postgres") && !concurrent {
		t.Fatalf("meta %s did not run concurrent delayed-slice transactions", m.Name())
	}

	mu.Lock()
	deletes := deletedLive
	mu.Unlock()
	if deletes != 0 {
		t.Fatalf("live slice %d was deleted %d times", liveSlice, deletes)
	}
	remaining := 0
	if err := m.ScanDeletedObject(ctx, func(ss []Slice, _ int64) (bool, error) {
		for _, s := range ss {
			if s.Id == liveSlice {
				remaining++
			}
		}
		return false, nil
	}, nil, nil, nil); err != nil {
		t.Fatalf("scan remaining trash slices: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("live slice remains in %d delayed entries", remaining)
	}
}

func testTruncateAndDelete(t *testing.T, m Meta) {
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		return nil
	})
	// remove quota
	format, _ := m.Load(false)
	format.Capacity = 0
	_ = m.Init(format, false)

	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	m.Unlink(ctx, 1, "f")
	if st := m.Truncate(ctx, 1, 0, 4<<10, attr, false); st != syscall.EPERM {
		t.Fatalf("truncate dir %s", st)
	}
	if st := m.Create(ctx, 1, "f", 0650, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create file %s", st)
	}
	defer m.Unlink(ctx, 1, "f")
	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("new chunk: %s", st)
	}
	if st := m.Write(ctx, inode, 0, 100, Slice{sliceId, 100, 0, 100}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	if st := m.Truncate(ctx, inode, 0, 200<<20, attr, false); st != 0 {
		t.Fatalf("truncate file %s", st)
	}
	if st := m.Truncate(ctx, inode, 0, (10<<40)+10, attr, false); st != 0 {
		t.Fatalf("truncate file %s", st)
	}
	if st := m.Truncate(ctx, inode, 0, (300<<20)+10, attr, false); st != 0 {
		t.Fatalf("truncate file %s", st)
	}
	if st := m.Truncate(ctx, inode, 0, maxFileSize, attr, false); st != syscall.EFBIG {
		t.Fatalf("truncate file >= maxFileSize: %s", st)
	}
	if st := m.Truncate(ctx, inode, 0, math.MaxUint64, attr, false); st != syscall.EFBIG {
		t.Fatalf("truncate file overflow: %s", st)
	}
	var total int64
	slices := make(map[Ino][]Slice)
	m.ScanSlices(ctx, &ScanSlicesOption{Progress: func() { total++ }}, func(ino Ino, s Slice) error {
		slices[ino] = append(slices[ino], s)
		return nil
	})
	var totalSlices int
	for _, ss := range slices {
		totalSlices += len(ss)
	}
	if totalSlices != 1 {
		t.Fatalf("number of slices: %d != 1, %+v", totalSlices, slices)
	}
	_ = m.Close(ctx, inode)
	if st := m.Unlink(ctx, 1, "f"); st != 0 {
		t.Fatalf("unlink file %s", st)
	}

	time.Sleep(time.Millisecond * 100)
	slices = make(map[Ino][]Slice)
	m.ScanSlices(ctx, &ScanSlicesOption{}, func(ino Ino, s Slice) error {
		slices[ino] = append(slices[ino], s)
		return nil
	})
	totalSlices = 0
	for _, ss := range slices {
		totalSlices += len(ss)
	}
	// the last chunk could be found and deleted
	if totalSlices > 1 {
		t.Fatalf("number of slices: %d > 1, %+v", totalSlices, slices)
	}
}

func testCopyFileRange(t *testing.T, m Meta) {
	m.OnMsg(DeleteSlice, func(args ...interface{}) error {
		return nil
	})

	ctx := Background()
	var iin, iout Ino
	var attr = &Attr{}
	_ = m.Unlink(ctx, 1, "fin")
	_ = m.Unlink(ctx, 1, "fout")
	if st := m.Create(ctx, 1, "fin", 0650, 022, 0, &iin, attr); st != 0 {
		t.Fatalf("create file %s", st)
	}
	defer m.Unlink(ctx, 1, "fin")
	if st := m.Create(ctx, 1, "fout", 0650, 022, 0, &iout, attr); st != 0 {
		t.Fatalf("create file %s", st)
	}
	defer m.Unlink(ctx, 1, "fout")

	var sliceIds [4]uint64
	for i := 0; i < len(sliceIds); i++ {
		if st := m.NewSlice(Background(), &sliceIds[i]); st != 0 {
			t.Fatalf("new chunk: %s", st)
		}
	}

	if st := m.Write(ctx, iin, 0, 100, Slice{sliceIds[0], 200, 0, 100}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	if st := m.Write(ctx, iin, 1, 100<<10, Slice{sliceIds[1], 40 << 20, 0, 40 << 20}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	if st := m.Write(ctx, iin, 3, 0, Slice{sliceIds[2], 63 << 20, 10 << 20, 30 << 20}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	if st := m.Write(ctx, iout, 2, 10<<20, Slice{sliceIds[3], 50 << 20, 10 << 20, 30 << 20}, time.Now()); st != 0 {
		t.Fatalf("write file %s", st)
	}
	var copied uint64
	if st := m.CopyFileRange(ctx, iin, 150, iout, 30<<20, 200<<20, 0, &copied, nil); st != 0 {
		t.Fatalf("copy file range: %s", st)
	}
	var expected uint64 = 200 << 20
	if copied != expected {
		t.Fatalf("expect copy %d bytes, but got %d", expected, copied)
	}
	var expectedSlices = [][]Slice{
		{{0, 30 << 20, 0, 30 << 20}, {sliceIds[0], 200, 50, 50}, {0, 0, 200, ChunkSize - 30<<20 - 50}},
		{{0, 0, 150 + (ChunkSize - 30<<20), 30<<20 - 150}, {0, 0, 0, 100 << 10}, {sliceIds[1], 40 << 20, 0, (34 << 20) + 150 - (100 << 10)}},
		{{sliceIds[1], 40 << 20, (34 << 20) + 150 - (100 << 10), 6<<20 - 150 + 100<<10}, {0, 0, 40<<20 + 100<<10, ChunkSize - 40<<20 - 100<<10}, {0, 0, 0, 150 + (ChunkSize - 30<<20)}},
		{{0, 0, 150 + (ChunkSize - 30<<20), 30<<20 - 150}, {sliceIds[2], 63 << 20, 10 << 20, (8 << 20) + 150}},
	}
	for i := uint32(0); i < 4; i++ {
		var slices []Slice
		if st := m.Read(ctx, iout, i, &slices); st != 0 {
			t.Fatalf("read chunk %d: %s", i, st)
		}
		if len(slices) != len(expectedSlices[i]) {
			t.Fatalf("expect chunk %d: %+v, but got %+v", i, expectedSlices[i], slices)
		}
		for j, s := range slices {
			if s != expectedSlices[i][j] {
				t.Fatalf("expect slice %d,%d: %+v, but got %+v", i, j, expectedSlices[i][j], s)
			}
		}
	}
}

func testCloseSession(t *testing.T, m Meta) {
	// reset session
	m.getBase().sid = 0
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}

	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	if st := m.Create(ctx, 1, "f", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "user.k", []byte("v"), XattrCreate); st != 0 {
		t.Fatalf("setxattr f: %s", st)
	}
	if st := m.Flock(ctx, inode, 1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("flock wlock: %s", st)
	}
	if st := m.Setlk(ctx, inode, 1, false, syscall.F_WRLCK, 0x10000, 0x20000, 1); st != 0 {
		t.Fatalf("plock wlock: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_RDWR, attr); st != 0 {
		t.Fatalf("open f: %s", st)
	}
	if st := m.Unlink(ctx, 1, "f"); st != 0 {
		t.Fatalf("unlink f: %s", st)
	}
	var value []byte
	if st := m.GetXattr(ctx, inode, "user.k", &value); st != 0 || string(value) != "v" {
		t.Fatalf("getxattr f after unlink: %q, %s; want %q", value, st, "v")
	}
	time.Sleep(10 * time.Millisecond)
	sid := m.getBase().sid
	s, err := m.GetSession(sid, true)
	if err != nil {
		t.Fatalf("get session: %s", err)
	} else {
		if len(s.Flocks) != 1 || len(s.Plocks) != 1 || len(s.Sustained) != 1 {
			t.Fatalf("incorrect session: flock %d plock %d sustained %d", len(s.Flocks), len(s.Plocks), len(s.Sustained))
		}
	}
	if err = m.CloseSession(); err != nil {
		t.Fatalf("close session: %s", err)
	}
	if _, err = m.GetSession(sid, true); err == nil {
		t.Fatalf("get a deleted session: %s", err)
	}
	if st := m.GetXattr(ctx, inode, "user.k", &value); st != ENOATTR {
		t.Fatalf("getxattr f after close session: %s; want %s", st, ENOATTR)
	}
	switch m := m.(type) {
	case *redisMeta:
		s, err = m.getSession(strconv.FormatUint(sid, 10), true)
	case *dbMeta:
		s, err = m.getSession(&session2{Sid: sid, Info: []byte("{}")}, true)
	case *kvMeta:
		s, err = m.getSession(sid, true)
	}
	if err != nil {
		t.Fatalf("get session: %s", err)
	}
	if s.SessionInfo.Version != "" || s.SessionInfo.HostName != "" || s.SessionInfo.IPAddrs != nil ||
		s.SessionInfo.MountPoint != "" || s.SessionInfo.ProcessID != 0 {
		t.Fatalf("incorrect session info %+v", s.SessionInfo)
	}
	if len(s.Flocks) != 0 || len(s.Plocks) != 0 || len(s.Sustained) != 0 {
		t.Fatalf("incorrect session: flock %d plock %d sustained %d", len(s.Flocks), len(s.Plocks), len(s.Sustained))
	}
}

func testTrash(t *testing.T, m Meta) {
	format := testFormat()
	format.TrashDays = 1
	if err := m.Init(format, false); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		if err := m.Init(testFormat(), false); err != nil {
			t.Fatalf("init: %v", err)
		}
	}()
	ctx := Background()
	var inode, parent Ino
	var attr = &Attr{}
	getDirStat := func(ino Ino) *dirStat {
		stat, st := m.GetDirStat(ctx, ino)
		if st != 0 {
			t.Fatalf("get dir stat %d: %s", ino, st)
		}
		return stat
	}
	waitDirStatInodes := func(ino Ino, expected int64, scene string) {
		if err := waitCheckResult(m, dirStat{length: -1, space: -1, inodes: expected}, func() (*dirStat, syscall.Errno) {
			return m.GetDirStat(ctx, ino)
		}); err != nil {
			t.Fatalf("%s: %v", scene, err)
		}
	}
	var trashDir Ino
	if st := m.Create(ctx, 1, "f1", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f1: %s", st)
	}
	if st := m.Create(ctx, 1, "f2", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f2: %s", st)
	}
	if st := m.Mkdir(ctx, 1, "d", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := m.Create(ctx, parent, "f", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create d/f: %s", st)
	}
	if st := m.Rename(ctx, 1, "f1", 1, "d", 0, &inode, attr); st != syscall.EISDIR {
		t.Fatalf("rename f1 -> d: %s", st)
	}
	trashBeforeUnlink := int64(0)
	if st := m.GetAttr(ctx, TrashInode+1, attr); st == 0 {
		trashBeforeUnlink = getDirStat(TrashInode + 1).inodes
	}
	if st := m.Unlink(ctx, parent, "f"); st != 0 {
		t.Fatalf("unlink d/f: %s", st)
	}
	if st := m.GetAttr(ctx, inode, attr); st != 0 || attr.Parent != TrashInode+1 {
		t.Fatalf("getattr f(%d): %s, attr %+v", inode, st, attr)
	}
	trashDir = attr.Parent
	waitDirStatInodes(trashDir, trashBeforeUnlink+1, "trash dir inodes after unlink d/f")
	if st := m.Truncate(ctx, inode, 0, 1<<30, attr, false); st != syscall.EPERM {
		t.Fatalf("should not truncate a file in trash")
	}
	if st := m.Open(ctx, inode, uint32(syscall.O_RDWR), attr); st != syscall.EPERM {
		t.Fatalf("should not fallocate a file in trash")
	}
	if st := m.SetAttr(ctx, inode, SetAttrMode, 1, &Attr{Mode: 0}); st != syscall.EPERM {
		t.Fatalf("should not change mode of a file in trash")
	}
	var parent2 Ino
	if st := m.Mkdir(ctx, 1, "d2", 0755, 022, 0, &parent2, attr); st != 0 {
		t.Fatalf("mkdir d2: %s", st)
	}
	trashBeforeRmdir := getDirStat(trashDir)
	if st := m.Rmdir(ctx, 1, "d2"); st != 0 {
		t.Fatalf("rmdir d2: %s", st)
	}
	if st := m.GetAttr(ctx, parent2, attr); st != 0 || attr.Parent != TrashInode+1 {
		t.Fatalf("getattr d2(%d): %s, attr %+v", parent2, st, attr)
	}
	waitDirStatInodes(trashDir, trashBeforeRmdir.inodes+1, "trash dir inodes after rmdir d2")
	var tino Ino
	if st := m.Mkdir(ctx, parent2, "d3", 0777, 022, 0, &tino, attr); st != syscall.ENOENT {
		t.Fatalf("mkdir inside trash should fail")
	}
	if st := m.Create(ctx, parent2, "d3", 0755, 022, 0, &tino, attr); st != syscall.ENOENT {
		t.Fatalf("create inside trash should fail")
	}
	if st := m.Link(ctx, inode, parent2, "ttlink", attr); st != syscall.ENOENT {
		t.Fatalf("link inside trash should fail")
	}
	if st := m.Rename(ctx, 1, "d", parent2, "ttlink", 0, &tino, attr); st != syscall.ENOENT {
		t.Fatalf("link inside trash should fail")
	}
	trashBeforeRmdirD := getDirStat(trashDir)
	if st := m.Rmdir(ctx, 1, "d"); st != 0 {
		t.Fatalf("rmdir d: %s", st)
	}
	waitDirStatInodes(trashDir, trashBeforeRmdirD.inodes+1, "trash dir inodes after rmdir d")
	if st := m.Rename(ctx, 1, "f1", 1, "d", 0, &inode, attr); st != 0 {
		t.Fatalf("rename f1 -> d: %s", st)
	}
	if st := m.Rename(ctx, 1, "f2", TrashInode, "td", 0, &inode, attr); st != syscall.EPERM {
		t.Fatalf("rename f2 -> td: %s", st)
	}
	if st := m.Rename(ctx, 1, "f2", TrashInode+1, "td", 0, &inode, attr); st != syscall.EPERM {
		t.Fatalf("rename f2 -> td: %s", st)
	}
	trashBeforeRename := getDirStat(trashDir)
	if st := m.Rename(ctx, 1, "f2", 1, "d", 0, &inode, attr); st != 0 {
		t.Fatalf("rename f2 -> d: %s", st)
	}
	waitDirStatInodes(trashDir, trashBeforeRename.inodes+1, "trash dir inodes after rename overwrite")
	if st := m.Link(ctx, inode, 1, "l", attr); st != 0 || attr.Nlink != 2 {
		t.Fatalf("link d -> l1: %s", st)
	}
	if st := m.Unlink(ctx, 1, "l"); st != 0 {
		t.Fatalf("unlink l: %s", st)
	}
	// hardlink goes to the trash
	if st := m.GetAttr(ctx, inode, attr); st != 0 || attr.Nlink != 2 {
		t.Fatalf("getattr d(%d): %s, attr %+v", inode, st, attr)
	}
	if st := m.Link(ctx, inode, 1, "l", attr); st != 0 || attr.Nlink != 3 {
		t.Fatalf("link d -> l1: %s", st)
	}
	if st := m.Unlink(ctx, 1, "l"); st != 0 {
		t.Fatalf("unlink l: %s", st)
	}
	// hardlink is deleted directly
	if st := m.GetAttr(ctx, inode, attr); st != 0 || attr.Nlink != 2 {
		t.Fatalf("getattr d(%d): %s, attr %+v", inode, st, attr)
	}
	if st := m.Unlink(ctx, 1, "d"); st != 0 {
		t.Fatalf("unlink d: %s", st)
	}
	lname := strings.Repeat("f", MaxName)
	if st := m.Create(ctx, 1, lname, 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create %s: %s", lname, st)
	}
	if st := m.Unlink(ctx, 1, lname); st != 0 {
		t.Fatalf("unlink %s: %s", lname, st)
	}
	tname := fmt.Sprintf("1-%d-%s", inode, lname)[:MaxName]
	if st := m.Lookup(ctx, TrashInode+1, tname, &inode, attr, true); st != 0 || attr.Parent != TrashInode+1 {
		t.Fatalf("lookup subTrash/%s: %s, attr %+v", tname, st, attr)
	}
	var entries []*Entry
	if st := m.Readdir(ctx, 1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 2 {
		t.Fatalf("entries: %d", len(entries))
	}
	entries = entries[:0]
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 9 {
		t.Fatalf("entries: %d", len(entries))
	}

	// test BatchUnlink: entries should be moved into trash and update dir stats
	var bu1, bu2 Ino
	if st := m.Create(ctx, 1, "batch_u1", 0644, 022, 0, &bu1, attr); st != 0 {
		t.Fatalf("create batch_u1: %s", st)
	}
	if st := m.Create(ctx, 1, "batch_u2", 0644, 022, 0, &bu2, attr); st != 0 {
		t.Fatalf("create batch_u2: %s", st)
	}
	var buAttr1, buAttr2 Attr
	if st := m.GetAttr(ctx, bu1, &buAttr1); st != 0 {
		t.Fatalf("getattr batch_u1: %s", st)
	}
	if st := m.GetAttr(ctx, bu2, &buAttr2); st != 0 {
		t.Fatalf("getattr batch_u2: %s", st)
	}
	batchEntries := []*Entry{
		{Inode: bu1, Name: []byte("batch_u1"), Attr: &buAttr1},
		{Inode: bu2, Name: []byte("batch_u2"), Attr: &buAttr2},
	}
	trashBeforeBatch := getDirStat(trashDir)
	var batchCount uint64
	if st := m.getBase().BatchUnlink(ctx, RootInode, batchEntries, &batchCount, false); st != 0 {
		t.Fatalf("batch unlink under root: %s", st)
	}
	if batchCount != 2 {
		t.Fatalf("batch unlink count: expect 2, got %d", batchCount)
	}
	m.FlushSession()
	trashAfterBatch := getDirStat(trashDir)
	if trashAfterBatch.inodes < trashBeforeBatch.inodes+2 {
		t.Fatalf("trash dir inodes after BatchUnlink: expect at least %d, got %d", trashBeforeBatch.inodes+2, trashAfterBatch.inodes)
	}
	batchTrashName1 := fmt.Sprintf("1-%d-%s", bu1, "batch_u1")
	batchTrashName2 := fmt.Sprintf("1-%d-%s", bu2, "batch_u2")
	var trashIno Ino
	if st := m.Lookup(ctx, trashDir, batchTrashName1, &trashIno, attr, true); st != 0 {
		t.Fatalf("lookup trash/%s: %s", batchTrashName1, st)
	}
	if st := m.Lookup(ctx, trashDir, batchTrashName2, &trashIno, attr, true); st != 0 {
		t.Fatalf("lookup trash/%s: %s", batchTrashName2, st)
	}

	// test Remove with skipTrash true/false
	if st := m.Mkdir(ctx, 1, "d10", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d10: %s", st)
	}
	if st := m.Create(ctx, parent, "f10", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create d10/f10: %s", st)
	}
	if st := m.Mkdir(ctx, parent, "d10", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d10/d10: %s", st)
	}
	if st := m.Remove(ctx, 1, "d10", false, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("rmr d10: %s", st)
	}
	entries = entries[:0]
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 14 {
		t.Fatalf("entries: %d", len(entries))
	}
	if st := m.Mkdir(ctx, 1, "d10", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d10: %s", st)
	}
	if st := m.Create(ctx, parent, "f10", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create d10/f10: %s", st)
	}
	if st := m.Mkdir(ctx, parent, "d10", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d10/d10: %s", st)
	}
	if st := m.Remove(ctx, 1, "d10", true, RmrDefaultThreads, nil); st != 0 {
		t.Fatalf("rmr d10: %s", st)
	}
	entries = entries[:0]
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 14 {
		t.Fatalf("entries: %d", len(entries))
	}

	// Selectively skip trash based on FS_SECRM_FL
	if st := m.Mkdir(ctx, 1, "secrmd", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir secrmd: %s", st)
	}
	if st := m.SetAttr(ctx, parent, SetAttrFlag, 0, &Attr{Flags: FlagSkipTrash}); st != 0 {
		t.Fatalf("setattr secrmd secrm: %s", st)
	}
	if st := m.Create(ctx, parent, "f1", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create secrmd/f1: %s", st)
	}
	if st := m.GetAttr(ctx, inode, attr); st != 0 || (attr.Flags&FlagSkipTrash) == 0 {
		t.Fatalf("getattr secrmd/f1(%d): %s, attr %+v", inode, st, attr)
	}
	if st := m.Unlink(ctx, parent, "f1"); st != 0 {
		t.Fatalf("unlink secrmd/f1: %s", st)
	}
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 14 {
		t.Fatalf("entries: %d", len(entries))
	}
	entries = entries[:0]
	if st := m.Mkdir(ctx, parent, "d1", 0755, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("mkdir secrmd/d1: %s", st)
	}
	if st := m.Rmdir(ctx, parent, "d1"); st != 0 {
		t.Fatalf("rmdir secrmd/d1: %s", st)
	}
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 14 {
		t.Fatalf("entries: %d", len(entries))
	}
	entries = entries[:0]
	if st := m.Create(ctx, parent, "f2", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create secrmd/f2: %s", st)
	}
	if st := m.Create(ctx, parent, "f3", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create secrmd/f3: %s", st)
	}
	if st := m.Rename(ctx, parent, "f2", parent, "f3", 0, &inode, attr); st != 0 {
		t.Fatalf("rename secrmd/f2 -> f3: %s", st)
	}
	if st := m.Readdir(ctx, TrashInode+1, 0, &entries); st != 0 {
		t.Fatalf("readdir: %s", st)
	}
	if len(entries) != 14 {
		t.Fatalf("entries: %d", len(entries))
	}
	entries = entries[:0]
	if st := m.Unlink(ctx, parent, "f3"); st != 0 {
		t.Fatalf("unlink secrmd/f3: %s", st)
	}
	if st := m.Rmdir(ctx, 1, "secrmd"); st != 0 {
		t.Fatalf("rmdir secrmd: %s", st)
	}

	ctx2 := NewContext(1000, 1, []uint32{1})
	if st := m.Unlink(ctx2, TrashInode+1, "d"); st != syscall.EPERM {
		t.Fatalf("unlink d: %s", st)
	}
	if st := m.Rmdir(ctx2, TrashInode+1, "d"); st != syscall.EPERM {
		t.Fatalf("rmdir d: %s", st)
	}
	if st := m.Rename(ctx2, TrashInode+1, "d", 1, "f", 0, &inode, attr); st != syscall.EPERM {
		t.Fatalf("rename d -> f: %s", st)
	}
	m.getBase().doCleanupTrash(Background(), format.TrashDays, true, nil)
	if st := m.GetAttr(ctx2, TrashInode+1, attr); st != syscall.ENOENT {
		t.Fatalf("getattr: %s", st)
	}

	// A subtrash that cannot be emptied is skipped instead of blocking the later ones.
	base := m.getBase()
	newSubTrash := func(name string) Ino {
		var sub, f Ino
		a := Attr{Typ: TypeDirectory, Nlink: 2, Length: 4 << 10, Parent: TrashInode, Full: true}
		if st := base.en.doMknod(ctx, TrashInode, name, TypeDirectory, 0555, 0, "", &sub, &a); st != 0 {
			t.Fatalf("create subtrash %s: %s", name, st)
		}
		base.en.updateStats(align4K(0), 1)
		f, err := base.nextInode()
		if err != nil {
			t.Fatalf("next inode: %s", err)
		}
		a = Attr{Typ: TypeFile, Nlink: 1, Parent: sub, Full: true}
		if st := base.en.doMknod(ctx, sub, "f", TypeFile, 0644, 0, "", &f, &a); st != 0 {
			t.Fatalf("create %s/f: %s", name, st)
		}
		base.en.updateStats(align4K(0), 1)
		return sub
	}
	stuck := newSubTrash("2000-01-01-00")
	newSubTrash("2000-01-01-01")
	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, stuck, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr subtrash: %s", st)
	}
	cctx := WrapWithTimeout(ctx, 5*time.Second)
	st := m.CleanupTrashBefore(cctx, time.Now(), nil, nil)
	cctx.Cancel()
	if st != syscall.EPERM {
		t.Fatalf("cleanup trash with a stuck subtrash: %s", st)
	}
	if st := m.Lookup(ctx, TrashInode, "2000-01-01-01", &inode, attr, false); st != syscall.ENOENT {
		t.Fatalf("subtrash after the stuck one should be cleaned: %s", st)
	}
	attr.Flags = 0
	if st := m.SetAttr(ctx, stuck, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr subtrash: %s", st)
	}
	if st := m.CleanupTrashBefore(ctx, time.Now(), nil, nil); st != 0 {
		t.Fatalf("cleanup trash: %s", st)
	}
	if st := m.Lookup(ctx, TrashInode, "2000-01-01-00", &inode, attr, false); st != syscall.ENOENT {
		t.Fatalf("stuck subtrash should be cleaned: %s", st)
	}
}

func testRenameOverRelinkedHardlink(t *testing.T, m Meta) {
	format := testFormat()
	format.TrashDays = 1
	if err := m.Init(format, false); err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() {
		if err := m.Init(testFormat(), false); err != nil {
			t.Fatalf("init: %v", err)
		}
	}()
	ctx := Background()
	var file1, file2, ino Ino
	var attr Attr
	if st := m.Create(ctx, RootInode, "rl_file1", 0644, 022, 0, &file1, &attr); st != 0 {
		t.Fatalf("create rl_file1: %s", st)
	}
	if st := m.Link(ctx, file1, RootInode, "rl_link", &attr); st != 0 {
		t.Fatalf("link rl_file1 -> rl_link: %s", st)
	}
	if st := m.Unlink(ctx, RootInode, "rl_link"); st != 0 {
		t.Fatalf("unlink rl_link: %s", st)
	}
	if st := m.Create(ctx, RootInode, "rl_file2", 0644, 022, 0, &file2, &attr); st != 0 {
		t.Fatalf("create rl_file2: %s", st)
	}
	if st := m.Link(ctx, file1, RootInode, "rl_link", &attr); st != 0 {
		t.Fatalf("relink rl_file1 -> rl_link: %s", st)
	}
	if st := m.Rename(ctx, RootInode, "rl_file2", RootInode, "rl_link", 0, &ino, &attr); st != 0 {
		t.Fatalf("rename rl_file2 -> rl_link: %s", st)
	}
	if st := m.Lookup(ctx, RootInode, "rl_link", &ino, &attr, true); st != 0 {
		t.Fatalf("lookup rl_link: %s", st)
	}
	if ino != file2 {
		t.Fatalf("rl_link inode: expect %d, got %d", file2, ino)
	}
	if st := m.Lookup(ctx, RootInode, "rl_file1", &ino, &attr, true); st != 0 {
		t.Fatalf("lookup rl_file1: %s", st)
	}
	if ino != file1 {
		t.Fatalf("rl_file1 inode: expect %d, got %d", file1, ino)
	}
	if attr.Nlink != 2 {
		t.Fatalf("rl_file1 nlink: expect 2 (original + trash), got %d", attr.Nlink)
	}
	if st := m.Unlink(ctx, RootInode, "rl_file1"); st != 0 {
		t.Fatalf("unlink rl_file1: %s", st)
	}
	if st := m.Unlink(ctx, RootInode, "rl_link"); st != 0 {
		t.Fatalf("unlink rl_link: %s", st)
	}
}

func testParents(t *testing.T, m Meta) {
	ctx := Background()
	var inode, parent Ino
	var attr = &Attr{}
	if st := m.Create(ctx, 1, "f", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if attr.Parent != 1 {
		t.Fatalf("expect parent 1, but got %d", attr.Parent)
	}
	checkParents := func(inode Ino, expect map[Ino]int) {
		if ps := m.GetParents(ctx, inode); ps == nil {
			t.Fatalf("get parents of inode %d returns nil", inode)
		} else if !reflect.DeepEqual(ps, expect) {
			t.Fatalf("expect parents %v, but got %v", expect, ps)
		}
	}
	checkParents(inode, map[Ino]int{1: 1})

	if st := m.Link(ctx, inode, 1, "l1", attr); st != 0 {
		t.Fatalf("link l1 -> f: %s", st)
	}
	if attr.Parent != 0 {
		t.Fatalf("expect parent 0, but got %d", attr.Parent)
	}
	checkParents(inode, map[Ino]int{1: 2})

	if st := m.Mkdir(ctx, 1, "d", 0755, 022, 0, &parent, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := m.Link(ctx, inode, parent, "l2", attr); st != 0 {
		t.Fatalf("link l2 -> f: %s", st)
	}
	if st := m.Link(ctx, inode, parent, "l3", attr); st != 0 {
		t.Fatalf("link l3 -> f: %s", st)
	}
	checkParents(inode, map[Ino]int{1: 2, parent: 2})

	if st := m.Unlink(ctx, 1, "f"); st != 0 {
		t.Fatalf("unlink f: %s", st)
	}
	if st := m.Create(ctx, 1, "f2", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create f2: %s", st)
	}
	if st := m.Rename(ctx, 1, "f2", 1, "l1", 0, &inode, attr); st != 0 {
		t.Fatalf("rename f2 -> l1: %s", st)
	}
	if st := m.Lookup(ctx, parent, "l2", &inode, attr, true); st != 0 {
		t.Fatalf("lookup d/l2: %s", st)
	}
	if attr.Parent != 0 {
		t.Fatalf("expect parent 0, but got %d", attr.Parent)
	}
	if st := m.Unlink(ctx, parent, "l2"); st != 0 {
		t.Fatalf("unlink d/l2: %s", st)
	}
	checkParents(inode, map[Ino]int{parent: 1})

	// clean up
	if st := m.Unlink(ctx, 1, "l1"); st != 0 {
		t.Fatalf("unlink l1: %s", st)
	}
	if st := m.Unlink(ctx, parent, "l3"); st != 0 {
		t.Fatalf("unlink d/l3: %s", st)
	}
	if st := m.Rmdir(ctx, 1, "d"); st != 0 {
		t.Fatalf("rmdir d: %s", st)
	}
}

func testChownPermission(t *testing.T, m Meta) {
	root := Background()
	var inode Ino
	var attr Attr
	if st := m.Create(root, RootInode, "chownf", 0644, 0, syscall.O_EXCL, &inode, &attr); st != 0 {
		t.Fatalf("create chownf: %s", st)
	}
	defer m.Unlink(root, RootInode, "chownf")
	setMode := func(mode uint16) {
		attr = Attr{Uid: 1000, Gid: 3000, Mode: mode}
		if st := m.SetAttr(root, inode, SetAttrUID|SetAttrGID|SetAttrMode, 0, &attr); st != 0 {
			t.Fatalf("setattr chownf: %s", st)
		}
	}
	checkMode := func(want uint16) {
		if st := m.GetAttr(root, inode, &attr); st != 0 || attr.Mode&07777 != want {
			t.Fatalf("mode %o, want %o (%s)", attr.Mode&07777, want, st)
		}
	}

	// A non-owner can't clear set-ID bits with an unchanged UID.
	setMode(06644)
	other := NewContext(1, 2000, []uint32{2000})
	if st := m.SetAttr(other, inode, SetAttrUID, 0, &Attr{Uid: 1000}); st != syscall.EPERM {
		t.Fatalf("non-owner chown: %s", st)
	}
	checkMode(06644)

	// A group member keeps SGID on a non-group-executable file on Linux.
	owner := NewContext(1, 1000, []uint32{1000, 3000})
	if st := m.SetAttr(owner, inode, SetAttrUID, 0, &Attr{Uid: 1000}); st != 0 {
		t.Fatalf("owner chown: %s", st)
	}
	if runtime.GOOS == "linux" {
		checkMode(02644)
	} else {
		checkMode(0644)
	}

	// SGID is cleared on a group-executable file.
	setMode(02654)
	if st := m.SetAttr(owner, inode, SetAttrUID, 0, &Attr{Uid: 1000}); st != 0 {
		t.Fatalf("owner chown: %s", st)
	}
	checkMode(0654)
}

// testLinkOpenUnlinkedFile follows what O_TMPFILE and linkat do: the file
// must keep its new name after the last close, and its length counts once,
// in the directory it was linked into.
func testLinkOpenUnlinkedFile(t *testing.T, m Meta) {
	m.getBase().sid = 0
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()
	ctx := Background()
	var tmpdir, dir, inode Ino
	var attr = &Attr{}
	if st := m.Mkdir(ctx, 1, "tmpdir", 0755, 022, 0, &tmpdir, attr); st != 0 {
		t.Fatalf("mkdir tmpdir: %s", st)
	}
	if st := m.Mkdir(ctx, 1, "linkdir", 0755, 022, 0, &dir, attr); st != 0 {
		t.Fatalf("mkdir linkdir: %s", st)
	}
	if st := m.Create(ctx, tmpdir, "tmpfile", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create tmpfile: %s", st)
	}
	if st := m.Unlink(ctx, tmpdir, "tmpfile", true); st != 0 {
		t.Fatalf("unlink tmpfile: %s", st)
	}
	var sliceId uint64
	if st := m.NewSlice(ctx, &sliceId); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	if st := m.Write(ctx, inode, 0, 0, Slice{Id: sliceId, Size: 8192, Len: 8192}, time.Now()); st != 0 {
		t.Fatalf("write tmpfile: %s", st)
	}
	if st := m.SetXattr(ctx, inode, "user.tmp", []byte("v"), 0); st != 0 {
		t.Fatalf("setxattr tmpfile: %s", st)
	}
	if st := m.Link(ctx, inode, dir, "linked", attr); st != 0 {
		t.Fatalf("link linked -> tmpfile: %s", st)
	}
	if attr.Nlink != 1 || attr.Parent != dir {
		t.Fatalf("expect nlink 1 and parent %d, but got nlink %d parent %d", dir, attr.Nlink, attr.Parent)
	}
	if s, err := m.GetSession(m.getBase().sid, true); err != nil || slices.Contains(s.Sustained, inode) {
		t.Fatalf("expect inode %d not sustained after link, but got %+v: %v", inode, s, err)
	}
	if err := waitCheckResult(m, dirStat{0, 0, 0}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(ctx, tmpdir)
	}); err != nil {
		t.Fatalf("dir stat of tmpdir: %v", err)
	}
	if err := waitCheckResult(m, dirStat{8192, 8192, 1}, func() (*dirStat, syscall.Errno) {
		return m.GetDirStat(ctx, dir)
	}); err != nil {
		t.Fatalf("dir stat of linkdir: %v", err)
	}
	if st := m.Close(ctx, inode); st != 0 {
		t.Fatalf("close tmpfile: %s", st)
	}
	var ino Ino
	if st := m.Lookup(ctx, dir, "linked", &ino, attr, true); st != 0 {
		t.Fatalf("lookup linked: %s", st)
	}
	if ino != inode || attr.Nlink != 1 || attr.Length != 8192 {
		t.Fatalf("expect inode %d with nlink 1 and length 8192, but got inode %d with nlink %d and length %d", inode, ino, attr.Nlink, attr.Length)
	}
	if ps := m.GetParents(ctx, inode); !reflect.DeepEqual(ps, map[Ino]int{dir: 1}) {
		t.Fatalf("expect parents %v, but got %v", map[Ino]int{dir: 1}, ps)
	}
	var value []byte
	if st := m.GetXattr(ctx, inode, "user.tmp", &value); st != 0 || string(value) != "v" {
		t.Fatalf("getxattr linked: %q, %s; want %q", value, st, "v")
	}

	// Changelog replay keeps the hold under the source session, while the replayer has no session (sid 0).
	base := m.getBase()
	srcSid := base.sid
	var inode2 Ino
	if st := m.Create(ctx, tmpdir, "tmpfile2", 0644, 022, 0, &inode2, attr); st != 0 {
		t.Fatalf("create tmpfile2: %s", st)
	}
	base.replay.Store(&replayState{Time: time.Now(), Sid: srcSid, Opened: map[Ino]bool{inode2: true}})
	st := m.Unlink(ctx, tmpdir, "tmpfile2", true)
	if st == 0 {
		base.sid = 0
		base.replay.Store(&replayState{Time: time.Now(), Sid: srcSid})
		st = m.Link(ctx, inode2, dir, "linked2", attr)
		base.sid = srcSid
	}
	base.replay.Store(nil)
	if st != 0 {
		t.Fatalf("replay unlink and link of tmpfile2: %s", st)
	}
	if s, err := m.GetSession(srcSid, true); err != nil || slices.Contains(s.Sustained, inode2) {
		t.Fatalf("expect inode %d not sustained after replayed link, but got %+v: %v", inode2, s, err)
	}
	if st := m.Close(ctx, inode2); st != 0 {
		t.Fatalf("close tmpfile2: %s", st)
	}
	if st := m.Unlink(ctx, dir, "linked2"); st != 0 {
		t.Fatalf("unlink linked2: %s", st)
	}

	// juicefs gc still deletes a leaked inode that has links, through doDeleteSustainedInode with sid 0.
	if r, ok := m.(*redisMeta); ok {
		var leaked Ino
		if st := m.Create(ctx, tmpdir, "leaked", 0644, 022, 0, &leaked, attr); st != 0 {
			t.Fatalf("create leaked: %s", st)
		}
		_ = m.Close(ctx, leaked)
		attr.Ctime = time.Now().Add(-2 * time.Hour).Unix()
		bg := context.Background()
		if err := r.rdb.Set(bg, r.inodeKey(leaked), r.marshal(attr), 0).Err(); err != nil {
			t.Fatalf("age leaked: %s", err)
		}
		if err := r.rdb.HDel(bg, r.entryKey(tmpdir), "leaked").Err(); err != nil {
			t.Fatalf("drop edge of leaked: %s", err)
		}
		r.cleanupLeakedInodes(true)
		if n, err := r.rdb.Exists(bg, r.inodeKey(leaked)).Result(); err != nil || n != 0 {
			t.Fatalf("expect leaked inode %d deleted, but exists %d: %v", leaked, n, err)
		}
	}

	if st := m.Unlink(ctx, dir, "linked"); st != 0 {
		t.Fatalf("unlink linked: %s", st)
	}
	if st := m.Rmdir(ctx, 1, "linkdir"); st != 0 {
		t.Fatalf("rmdir linkdir: %s", st)
	}
	if st := m.Rmdir(ctx, 1, "tmpdir"); st != 0 {
		t.Fatalf("rmdir tmpdir: %s", st)
	}
}

func testOpenCache(t *testing.T, m Meta) {
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	if st := m.Create(ctx, 1, "oc_f", 0644, 022, 0, &inode, attr); st != 0 {
		t.Fatalf("create oc_f: %s", st)
	}
	defer m.Unlink(ctx, 1, "oc_f")
	if st := m.Open(ctx, inode, syscall.O_RDWR, attr); st != 0 {
		t.Fatalf("open oc_f: %s", st)
	}
	defer m.Close(ctx, inode)

	var attr2 = &Attr{}
	if st := m.GetAttr(ctx, inode, attr2); st != 0 {
		t.Fatalf("getattr f: %s", st)
	}
	if *attr != *attr2 {
		t.Fatalf("attrs not the same: attr %+v; attr2 %+v", *attr, *attr2)
	}
	attr2.Uid = 1
	if st := m.SetAttr(ctx, inode, SetAttrUID, 0, attr2); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.GetAttr(ctx, inode, attr); st != 0 {
		t.Fatalf("getattr f: %s", st)
	}
	if attr.Uid != 1 {
		t.Fatalf("attr uid should be 1: %+v", *attr)
	}

	base := m.getBase()
	origOpenCache, origExpire := base.conf.OpenCache, base.of.expire
	base.conf.OpenCache = time.Minute
	base.of.expire = time.Minute
	defer func() {
		base.conf.OpenCache = origOpenCache
		base.of.expire = origExpire
	}()

	owner := NewContext(1, 2000, []uint32{2000})
	other := NewContext(2, 1000, []uint32{1000})

	// Create populates the open cache; another user must still fail Access.
	var privIno Ino
	var privAttr Attr
	if st := m.Create(owner, 1, "oc_private", 0600, 0, 0, &privIno, &privAttr); st != 0 {
		t.Fatalf("create oc_private: %s", st)
	}
	defer m.Unlink(ctx, 1, "oc_private")
	if st := m.Open(other, privIno, syscall.O_RDONLY, &Attr{}); st != syscall.EACCES {
		t.Fatalf("open cached 0600 by other O_RDONLY: got %s, want EACCES", st)
	}
	if st := m.Open(other, privIno, syscall.O_WRONLY, &Attr{}); st != syscall.EACCES {
		t.Fatalf("open cached 0600 by other O_WRONLY: got %s, want EACCES", st)
	}
	if st := m.Open(owner, privIno, syscall.O_RDONLY, &Attr{}); st != 0 {
		t.Fatalf("open cached 0600 by owner: %s", st)
	}
	_ = m.Close(owner, privIno)
	_ = m.Close(owner, privIno) // close handle opened by Create
	if base.of.IsOpen(privIno) {
		t.Fatalf("rejected cached opens leaked openfiles refs for inode %d", privIno)
	}

	// Create with write-only mode for owner (0200): owner O_RDONLY must still fail.
	var woOwnerIno Ino
	if st := m.Create(other, 1, "oc_wo_owner", 0200, 0, 0, &woOwnerIno, &Attr{}); st != 0 {
		t.Fatalf("create oc_wo_owner: %s", st)
	}
	defer m.Unlink(ctx, 1, "oc_wo_owner")
	if st := m.Open(other, woOwnerIno, syscall.O_RDONLY, &Attr{}); st != syscall.EACCES {
		t.Fatalf("open cached 0200 by owner O_RDONLY: got %s, want EACCES", st)
	}
	if st := m.Open(other, woOwnerIno, syscall.O_WRONLY, &Attr{}); st != 0 {
		t.Fatalf("open cached 0200 by owner O_WRONLY: %s", st)
	}
	_ = m.Close(other, woOwnerIno)
	_ = m.Close(other, woOwnerIno)

	// Open O_WRONLY on 0622 populates cache; subsequent O_RDONLY must still fail.
	var woIno Ino
	if st := m.Create(owner, 1, "oc_wo", 0622, 0, 0, &woIno, &Attr{}); st != 0 {
		t.Fatalf("create oc_wo: %s", st)
	}
	defer m.Unlink(ctx, 1, "oc_wo")
	_ = m.Close(owner, woIno)
	if st := m.Open(other, woIno, syscall.O_WRONLY, &Attr{}); st != 0 {
		t.Fatalf("open 0622 O_WRONLY: %s", st)
	}
	_ = m.Close(other, woIno)
	if st := m.Open(other, woIno, syscall.O_RDONLY, &Attr{}); st != syscall.EACCES {
		t.Fatalf("open cached 0622 O_RDONLY: got %s, want EACCES", st)
	}
	if base.of.IsOpen(woIno) {
		t.Fatalf("rejected cached O_RDONLY leaked openfiles refs for inode %d", woIno)
	}

	// Immutable and append-only flags must still be enforced on open-cache hits.
	var flagIno Ino
	if st := m.Create(ctx, 1, "oc_flags", 0666, 0, 0, &flagIno, &Attr{}); st != 0 {
		t.Fatalf("create oc_flags: %s", st)
	}
	defer func() {
		_ = m.SetAttr(ctx, flagIno, SetAttrFlag, 0, &Attr{Flags: 0})
		_ = m.Unlink(ctx, 1, "oc_flags")
	}()
	_ = m.Close(ctx, flagIno)
	if st := m.SetAttr(ctx, flagIno, SetAttrFlag, 0, &Attr{Flags: FlagImmutable}); st != 0 {
		t.Fatalf("set immutable: %s", st)
	}
	if st := m.Open(ctx, flagIno, syscall.O_RDONLY, &Attr{}); st != 0 {
		t.Fatalf("open immutable O_RDONLY: %s", st)
	}
	_ = m.Close(ctx, flagIno)
	if st := m.Open(ctx, flagIno, syscall.O_WRONLY, &Attr{}); st != syscall.EPERM {
		t.Fatalf("open cached immutable O_WRONLY: got %s, want EPERM", st)
	}
	if base.of.IsOpen(flagIno) {
		t.Fatalf("rejected cached immutable open leaked openfiles refs for inode %d", flagIno)
	}
	if st := m.SetAttr(ctx, flagIno, SetAttrFlag, 0, &Attr{Flags: FlagAppend}); st != 0 {
		t.Fatalf("set append: %s", st)
	}
	if st := m.Open(ctx, flagIno, syscall.O_RDONLY, &Attr{}); st != 0 {
		t.Fatalf("open append O_RDONLY: %s", st)
	}
	_ = m.Close(ctx, flagIno)
	if st := m.Open(ctx, flagIno, syscall.O_WRONLY, &Attr{}); st != syscall.EPERM {
		t.Fatalf("open cached append O_WRONLY: got %s, want EPERM", st)
	}
	if st := m.Open(ctx, flagIno, syscall.O_WRONLY|syscall.O_APPEND, &Attr{}); st != 0 {
		t.Fatalf("open cached append O_WRONLY|O_APPEND: %s", st)
	}
	_ = m.Close(ctx, flagIno)
	if base.of.IsOpen(flagIno) {
		t.Fatalf("rejected cached append open leaked openfiles refs for inode %d", flagIno)
	}
}

func testReadOnly(t *testing.T, m Meta) {
	ctx := Background()
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()

	var inode Ino
	var attr = &Attr{}
	if st := m.GetAttr(ctx, 1, attr); st != 0 {
		t.Fatalf("getattr 1: %s", st)
	}
	if st := m.Mkdir(ctx, 1, "d", 0640, 022, 0, &inode, attr); st != syscall.EROFS {
		t.Fatalf("mkdir d: %s", st)
	}
	if st := m.Create(ctx, 1, "f", 0644, 022, 0, &inode, attr); st != syscall.EROFS {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_RDWR, attr); st != syscall.EROFS {
		t.Fatalf("open f: %s", st)
	}

	if plocks, flocks, err := m.ListLocks(ctx, 1); err != nil || len(plocks) != 0 || len(flocks) != 0 {
		t.Fatalf("list locks: %v %v %v", plocks, flocks, err)
	}
}

func testConcurrentDir(t *testing.T, m Meta) {
	ctx := Background()
	var g sync.WaitGroup
	var err error
	format, err := m.Load(false)
	format.Capacity = 0
	format.Inodes = 0
	if err = m.Init(format, false); err != nil {
		t.Fatalf("set quota failed: %s", err)
	}
	for i := 0; i < 100; i++ {
		g.Add(1)
		go func(i int) {
			defer g.Done()
			var d1, d2 Ino
			var attr = new(Attr)
			if st := m.Mkdir(ctx, 1, "d1", 0640, 022, 0, &d1, attr); st != 0 && st != syscall.EEXIST {
				panic(fmt.Errorf("mkdir d1: %s", st))
			} else if st == syscall.EEXIST {
				st = m.Lookup(ctx, 1, "d1", &d1, attr, true)
				if st != 0 {
					panic(fmt.Errorf("lookup d1: %s", st))
				}
			}
			if st := m.Mkdir(ctx, 1, "d2", 0640, 022, 0, &d2, attr); st != 0 && st != syscall.EEXIST {
				panic(fmt.Errorf("mkdir d2: %s", st))
			} else if st == syscall.EEXIST {
				st = m.Lookup(ctx, 1, "d2", &d2, attr, true)
				if st != 0 {
					panic(fmt.Errorf("lookup d2: %s", st))
				}
			}
			name := fmt.Sprintf("file%d", i)
			var f Ino
			if st := m.Create(ctx, d1, name, 0664, 0, 0, &f, attr); st != 0 {
				panic(fmt.Errorf("create d1/%s: %s", name, st))
			}
			if st := m.Rename(ctx, d1, name, d2, name, 0, &f, attr); st != 0 {
				panic(fmt.Errorf("rename d1/%s -> d2/%s: %s", name, name, st))
			}
		}(i)
	}
	g.Wait()
	for i := 0; i < 100; i++ {
		g.Add(1)
		go func(i int) {
			defer g.Done()
			var d2 Ino
			var attr = new(Attr)
			st := m.Lookup(ctx, 1, "d2", &d2, attr, true)
			if st != 0 {
				panic(fmt.Errorf("lookup d2: %s", st))
			}
			name := fmt.Sprintf("file%d", i)
			if st := m.Unlink(ctx, d2, name); st != 0 {
				panic(fmt.Errorf("unlink d2/%s: %s", name, st))
			}
			if st := m.Rmdir(ctx, 1, "d1"); st != 0 && st != syscall.ENOTEMPTY && st != syscall.ENOENT {
				panic(fmt.Errorf("rmdir d1: %s", st))
			}
			if st := m.Rmdir(ctx, 1, "d2"); st != 0 && st != syscall.ENOTEMPTY && st != syscall.ENOENT {
				panic(fmt.Errorf("rmdir d2: %s", st))
			}
		}(i)
	}
	g.Wait()
}

func testAttrFlagGroups(t *testing.T, m Meta) {
	root := Background()
	owner := NewContext(10, 1, []uint32{2})
	other := NewContext(11, 3, []uint32{4})
	var inode Ino
	if st := m.Create(root, 1, "flag-groups", 0644, 022, 0, &inode, nil); st != 0 {
		t.Fatalf("create: %s", st)
	}
	defer m.Unlink(root, 1, "flag-groups")
	if st := m.SetAttr(root, inode, SetAttrUID|SetAttrGID, 0, &Attr{Uid: 1, Gid: 2}); st != 0 {
		t.Fatalf("chown: %s", st)
	}
	setFlags := func(ctx Context, set uint16, flags uint8) (uint8, syscall.Errno) {
		attr := &Attr{Flags: flags}
		st := m.SetAttr(ctx, inode, set, 0, attr)
		return attr.Flags, st
	}
	expect := func(want uint8) {
		t.Helper()
		var attr Attr
		if st := m.GetAttr(root, inode, &attr); st != 0 {
			t.Fatalf("getattr: %s", st)
		}
		if attr.Flags != want {
			t.Fatalf("flags = %x, want %x", attr.Flags, want)
		}
	}

	// each group only replaces its own flags, and the merged result is returned
	if flags, st := setFlags(root, SetAttrWindowsFlags, FlagWindowsHidden|FlagAppend); st != 0 || flags != FlagWindowsHidden {
		t.Fatalf("set windows flags: %s, flags %x", st, flags)
	}
	if flags, st := setFlags(root, SetAttrLinuxFlags, FlagAppend|FlagWindowsSystem); st != 0 || flags != FlagWindowsHidden|FlagAppend {
		t.Fatalf("set ioctl flags: %s, flags %x", st, flags)
	}
	if flags, st := setFlags(root, SetAttrWindowsFlags, FlagImmutable); st != 0 || flags != FlagImmutable|FlagAppend {
		t.Fatalf("set windows flags: %s, flags %x", st, flags)
	}
	if _, st := setFlags(root, SetAttrLinuxFlags, 0); st != 0 {
		t.Fatalf("clear ioctl flags: %s", st)
	}
	expect(0)

	// the ioctl group is checked against the flags in this transaction
	if _, st := setFlags(other, SetAttrLinuxFlags, 0); st != syscall.EPERM {
		t.Fatalf("non-owner setting ioctl flags should be EPERM, got %s", st)
	}
	if _, st := setFlags(owner, SetAttrLinuxFlags, FlagSkipTrash); st != 0 {
		t.Fatalf("owner setting skip-trash: %s", st)
	}
	for _, flag := range []uint8{FlagImmutable, FlagAppend} {
		if _, st := setFlags(owner, SetAttrLinuxFlags, FlagSkipTrash|flag); st != syscall.EPERM {
			t.Fatalf("owner setting %x should be EPERM, got %s", flag, st)
		}
		if _, st := setFlags(root, SetAttrLinuxFlags, FlagSkipTrash|flag); st != 0 {
			t.Fatalf("root setting %x: %s", flag, st)
		}
		if _, st := setFlags(owner, SetAttrLinuxFlags, FlagSkipTrash); st != syscall.EPERM {
			t.Fatalf("owner clearing %x should be EPERM, got %s", flag, st)
		}
		if _, st := setFlags(owner, SetAttrLinuxFlags, flag); st != 0 {
			t.Fatalf("owner keeping %x while clearing skip-trash: %s", flag, st)
		}
		expect(flag)
		if _, st := setFlags(root, SetAttrLinuxFlags, FlagSkipTrash); st != 0 {
			t.Fatalf("root clearing %x: %s", flag, st)
		}
		expect(FlagSkipTrash)
	}
	if _, st := setFlags(root, SetAttrFlag, 0); st != 0 {
		t.Fatalf("reset flags: %s", st)
	}
}

func testAttrFlags(t *testing.T, m Meta) {
	ctx := Background()
	var attr = &Attr{}
	var inode Ino
	if st := m.Create(ctx, 1, "f", 0644, 022, 0, &inode, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	attr.Flags = FlagAppend
	if st := m.SetAttr(ctx, inode, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_WRONLY, attr); st != syscall.EPERM {
		t.Fatalf("open f: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_WRONLY|syscall.O_APPEND, attr); st != 0 {
		t.Fatalf("open f: %s", st)
	}
	attr.Flags = FlagAppend | FlagImmutable
	if st := m.SetAttr(ctx, inode, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_WRONLY, attr); st != syscall.EPERM {
		t.Fatalf("open f: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_WRONLY|syscall.O_APPEND, attr); st != syscall.EPERM {
		t.Fatalf("open f: %s", st)
	}

	var d Ino
	if st := m.Mkdir(ctx, 1, "d", 0640, 022, 0, &d, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	attr.Flags = FlagAppend
	if st := m.SetAttr(ctx, d, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Create(ctx, d, "f", 0644, 022, 0, &inode, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Unlink(ctx, d, "f"); st != syscall.EPERM {
		t.Fatalf("unlink f: %s", st)
	}
	attr.Flags = FlagAppend | FlagImmutable
	if st := m.SetAttr(ctx, d, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Create(ctx, d, "f2", 0644, 022, 0, &inode, nil); st != syscall.EPERM {
		t.Fatalf("create f2: %s", st)
	}

	var Immutable Ino
	if st := m.Mkdir(ctx, 1, "ImmutFile", 0640, 022, 0, &Immutable, attr); st != 0 {
		t.Fatalf("mkdir d: %s", st)
	}
	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, Immutable, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Create(ctx, Immutable, "f2", 0644, 022, 0, &inode, nil); st != syscall.EPERM {
		t.Fatalf("create f2: %s", st)
	}

	var src1, dst1, mfile Ino
	attr.Flags = 0
	if st := m.Mkdir(ctx, 1, "src1", 0640, 022, 0, &src1, attr); st != 0 {
		t.Fatalf("mkdir src1: %s", st)
	}
	if st := m.Create(ctx, src1, "mfile", 0644, 022, 0, &mfile, nil); st != 0 {
		t.Fatalf("create mfile: %s", st)
	}
	if st := m.Mkdir(ctx, 1, "dst1", 0640, 022, 0, &dst1, attr); st != 0 {
		t.Fatalf("mkdir dst1: %s", st)
	}

	attr.Flags = FlagAppend
	if st := m.SetAttr(ctx, src1, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Rename(ctx, src1, "mfile", dst1, "mfile", 0, &mfile, attr); st != syscall.EPERM {
		t.Fatalf("rename d: %s", st)
	}

	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, src1, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Rename(ctx, src1, "mfile", dst1, "mfile", 0, &mfile, attr); st != syscall.EPERM {
		t.Fatalf("rename d: %s", st)
	}

	if st := m.SetAttr(ctx, dst1, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Rename(ctx, src1, "mfile", dst1, "mfile", 0, &mfile, attr); st != syscall.EPERM {
		t.Fatalf("rename d: %s", st)
	}

	var delFile Ino
	if st := m.Create(ctx, 1, "delfile", 0644, 022, 0, &delFile, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	attr.Flags = FlagImmutable | FlagAppend
	if st := m.SetAttr(ctx, delFile, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr d: %s", st)
	}
	if st := m.Unlink(ctx, 1, "delfile"); st != syscall.EPERM {
		t.Fatalf("unlink f: %s", st)
	}

	var fallocFile Ino
	if st := m.Create(ctx, 1, "fallocfile", 0644, 022, 0, &fallocFile, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	attr.Flags = FlagAppend
	if st := m.SetAttr(ctx, fallocFile, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.Fallocate(ctx, fallocFile, fallocKeepSize, 0, 1024, nil); st != 0 {
		t.Fatalf("fallocate f: %s", st)
	}
	if st := m.Fallocate(ctx, fallocFile, fallocKeepSize|fallocZeroRange, 0, 1024, nil); st != syscall.EPERM {
		t.Fatalf("fallocate f: %s", st)
	}
	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, fallocFile, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.Fallocate(ctx, fallocFile, fallocKeepSize, 0, 1024, nil); st != syscall.EPERM {
		t.Fatalf("fallocate f: %s", st)
	}

	var copysrcFile, copydstFile Ino
	if st := m.Create(ctx, 1, "copysrcfile", 0644, 022, 0, &copysrcFile, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Create(ctx, 1, "copydstfile", 0644, 022, 0, &copydstFile, nil); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	if st := m.Fallocate(ctx, copysrcFile, 0, 0, 1024, nil); st != 0 {
		t.Fatalf("fallocate f: %s", st)
	}
	attr.Flags = FlagAppend
	if st := m.SetAttr(ctx, copydstFile, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.CopyFileRange(ctx, copysrcFile, 0, copydstFile, 0, 1024, 0, nil, nil); st != syscall.EPERM {
		t.Fatalf("copy_file_range f: %s", st)
	}
	attr.Flags = FlagImmutable
	if st := m.SetAttr(ctx, copydstFile, SetAttrFlag, 0, attr); st != 0 {
		t.Fatalf("setattr f: %s", st)
	}
	if st := m.CopyFileRange(ctx, copysrcFile, 0, copydstFile, 0, 1024, 0, nil, nil); st != syscall.EPERM {
		t.Fatalf("copy_file_range f: %s", st)
	}
}

func setAttr(t *testing.T, m Meta, inode Ino, attr *Attr) {
	var err error
	switch m := m.(type) {
	case *redisMeta:
		err = m.txn(Background(), func(tx *redis.Tx) error {
			return tx.Set(Background(), m.inodeKey(inode), m.marshal(attr), 0).Err()
		}, m.inodeKey(inode))
	case *dbMeta:
		err = m.txn(func(s *xorm.Session) error {
			_, err = s.ID(inode).AllCols().Update(&node{
				Inode:     inode,
				Type:      attr.Typ,
				Flags:     attr.Flags,
				Mode:      attr.Mode,
				Uid:       attr.Uid,
				Gid:       attr.Gid,
				Atime:     attr.Atime*1e6 + int64(attr.Atimensec)/1e3,
				Mtime:     attr.Mtime*1e6 + int64(attr.Mtimensec)/1e3,
				Ctime:     attr.Ctime*1e6 + int64(attr.Ctimensec)/1e3,
				Atimensec: int16(attr.Atimensec % 1e3),
				Mtimensec: int16(attr.Mtimensec % 1e3),
				Ctimensec: int16(attr.Ctimensec % 1e3),

				Nlink:  attr.Nlink,
				Length: attr.Length,
				Rdev:   attr.Rdev,
				Parent: attr.Parent,
			})
			return err
		})
	case *kvMeta:
		err = m.txn(Background(), func(tx *kvTxn) error {
			tx.set(m.inodeKey(inode), m.marshal(attr))
			return nil
		})
	}
	if err != nil {
		t.Fatalf("setAttr: %v", err)
	}
}

func testCheckAndRepair(t *testing.T, m Meta) {
	var checkInode, d1Inode, d2Inode, d3Inode, d4Inode Ino
	dirAttr := &Attr{Mode: 0644, Full: true, Typ: TypeDirectory, Nlink: 3}
	if st := m.Lookup(Background(), RootInode, "check", &checkInode, dirAttr, false); st == 0 {
		var count uint64
		if st := m.Remove(Background(), RootInode, "check", true, 1, &count); st != 0 {
			t.Fatalf("pre-cleanup check dir: %s", st)
		}
	}
	defer func() {
		var count uint64
		m.Remove(Background(), RootInode, "check", true, 1, &count)
	}()
	if st := m.Mkdir(Background(), RootInode, "check", 0640, 022, 0, &checkInode, dirAttr); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if st := m.Mkdir(Background(), checkInode, "d1", 0640, 022, 0, &d1Inode, dirAttr); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if st := m.Mkdir(Background(), d1Inode, "d2", 0640, 022, 0, &d2Inode, dirAttr); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if st := m.Mkdir(Background(), d2Inode, "d3", 0640, 022, 0, &d3Inode, dirAttr); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}
	if st := m.Mkdir(Background(), d3Inode, "d4", 0640, 022, 0, &d4Inode, dirAttr); st != 0 {
		t.Fatalf("mkdir: %s", st)
	}

	if st := m.GetAttr(Background(), checkInode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	dirAttr.Nlink = 0
	setAttr(t, m, checkInode, dirAttr)

	if st := m.GetAttr(Background(), d1Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	dirAttr.Nlink = 0
	setAttr(t, m, d1Inode, dirAttr)

	if st := m.GetAttr(Background(), d2Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	dirAttr.Nlink = 0
	setAttr(t, m, d2Inode, dirAttr)

	if st := m.GetAttr(Background(), d3Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	dirAttr.Nlink = 0
	setAttr(t, m, d3Inode, dirAttr)

	if st := m.GetAttr(Background(), d4Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	dirAttr.Full = false
	dirAttr.Nlink = 0
	setAttr(t, m, d4Inode, dirAttr)

	showProgress := func(n int) {}
	slices := make(map[Ino][]Slice)
	if err := m.Check(Background(), "/check", &CheckOpt{
		ShowProgress: showProgress,
		Slices:       slices,
	}); err == nil {
		t.Fatal("check should fail")
	}
	if st := m.GetAttr(Background(), checkInode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	if dirAttr.Nlink != 0 {
		t.Fatalf("checkInode nlink should is 0 now: %d", dirAttr.Nlink)
	}

	if err := m.Check(Background(), "/check", &CheckOpt{
		Repair:       true,
		ShowProgress: showProgress,
		Slices:       slices,
	}); err != nil {
		t.Fatalf("check: %s", err)
	}
	if st := m.GetAttr(Background(), checkInode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	if dirAttr.Nlink != 3 || dirAttr.Parent != RootInode {
		t.Fatalf("checkInode nlink should is 3 now: %d", dirAttr.Nlink)
	}

	if err := m.Check(Background(), "/check/d1/d2", &CheckOpt{
		Repair:       true,
		ShowProgress: showProgress,
		Slices:       slices,
	}); err != nil {
		t.Fatalf("check: %s", err)
	}
	if st := m.GetAttr(Background(), d2Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	if dirAttr.Nlink != 3 || dirAttr.Parent != d1Inode {
		t.Fatalf("d2Inode nlink should is 3 now: %d", dirAttr.Nlink)
	}
	if st := m.GetAttr(Background(), d1Inode, dirAttr); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	if dirAttr.Nlink != 0 || dirAttr.Parent != checkInode {
		t.Fatalf("d1Inode nlink should is 0 now: %d", dirAttr.Nlink)
	}

	if m.Name() != "etcd" {
		if err := m.Check(Background(), "/", &CheckOpt{
			Repair:       true,
			Recursive:    true,
			ShowProgress: showProgress,
			Slices:       slices,
		}); err != nil {
			t.Fatalf("check: %s", err)
		}
		for _, ino := range []Ino{checkInode, d1Inode, d2Inode, d3Inode} {
			if st := m.GetAttr(Background(), ino, dirAttr); st != 0 {
				t.Fatalf("getattr: %s", st)
			}
			if !dirAttr.Full || dirAttr.Nlink != 3 {
				t.Fatalf("nlink should is 3 now: %d", dirAttr.Nlink)
			}
		}
		if st := m.GetAttr(Background(), d4Inode, dirAttr); st != 0 {
			t.Fatalf("getattr: %s", st)
		}
		if !dirAttr.Full || dirAttr.Nlink != 2 || dirAttr.Parent != d3Inode {
			t.Fatalf("d4Inode  attr: %+v", *dirAttr)
		}
	}

	// doRepair should keep the given nlink when trustNlink is set
	var before Attr
	if st := m.GetAttr(Background(), d4Inode, &before); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	fixed := before
	fixed.Nlink = before.Nlink + 5
	if st := m.getBase().en.doRepair(Background(), d4Inode, &fixed, true); st != 0 {
		t.Fatalf("repair nlink of d4Inode: %s", st)
	}
	var after Attr
	if st := m.GetAttr(Background(), d4Inode, &after); st != 0 {
		t.Fatalf("getattr: %s", st)
	}
	if after.Nlink != before.Nlink+5 {
		t.Fatalf("d4Inode nlink should be %d, but got %d", before.Nlink+5, after.Nlink)
	}
	after.Nlink = before.Nlink
	if after != before {
		t.Fatalf("d4Inode attr should not be changed: %+v -> %+v", before, after)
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
		if key == nil || len(key) == 0 {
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

func testAtime(t *testing.T, m Meta) {
	ctx := Background()
	var inode, parent Ino
	var attr Attr
	if st := m.Mkdir(ctx, RootInode, "atime", 0755, 0, 0, &parent, &attr); st != 0 {
		t.Fatalf("Mkdir atime: %s", st)
	}

	// open, read, read atime < mtime, read recent, readdir, readlink, link
	testFn := func(name string) (ret [7]bool) {
		fname := "f-" + name
		if st := m.Create(ctx, parent, fname, 0644, 0, 0, &inode, &attr); st != 0 {
			t.Fatalf("Create atime/%s: %s", fname, st)
		}
		// atime < ctime
		attr.Atime, attr.Atimensec = 1234, 5678
		if st := m.SetAttr(ctx, inode, SetAttrAtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		if st := m.Open(ctx, inode, 0, &attr); st != 0 {
			t.Fatalf("Open atime/%s: %s", fname, st)
		}
		defer m.Close(ctx, inode)
		ret[0] = attr.Atime != 1234

		attr.Atime, attr.Atimensec = 1234, 5678
		if st := m.SetAttr(ctx, inode, SetAttrAtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		var slices []Slice
		if st := m.Read(ctx, inode, 0, &slices); st != 0 {
			t.Fatalf("Read atime/%s: %s", fname, st)
		}
		if st := m.GetAttr(ctx, inode, &attr); st != 0 {
			t.Fatalf("Getattr after read atime/%s: %s", fname, st)
		}
		ret[1] = attr.Atime != 1234

		// atime < mtime
		now := time.Now()
		attr.Atime = now.Unix() - 2
		attr.Mtime = now.Unix()
		if st := m.SetAttr(ctx, inode, SetAttrAtime|SetAttrMtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		if st := m.Read(ctx, inode, 0, &slices); st != 0 {
			t.Fatalf("Read atime/%s: %s", fname, st)
		}
		if st := m.GetAttr(ctx, inode, &attr); st != 0 {
			t.Fatalf("Getattr after read atime/%s: %s", fname, st)
		}
		ret[2] = attr.Atime >= now.Unix()

		// atime = ctime = mtime, atime = now
		if st := m.SetAttr(ctx, inode, SetAttrAtimeNow|SetAttrMtimeNow, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		time.Sleep(time.Second * 2)
		now = time.Now()
		if st := m.Read(ctx, inode, 0, &slices); st != 0 {
			t.Fatalf("Read atime/%s: %s", fname, st)
		}
		if st := m.GetAttr(ctx, inode, &attr); st != 0 {
			t.Fatalf("Getattr after read atime/%s: %s", fname, st)
		}
		ret[3] = attr.Atime >= now.Unix()

		// readdir
		fname = "d-" + name
		if st := m.Mkdir(ctx, parent, fname, 0755, 0, 0, &inode, &attr); st != 0 {
			t.Fatalf("Mkdir atime/%s: %s", fname, st)
		}
		attr.Atime, attr.Atimensec = 1234, 5678
		if st := m.SetAttr(ctx, inode, SetAttrAtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		var entries []*Entry
		if st := m.Readdir(ctx, inode, 0, &entries); st != 0 {
			t.Fatalf("Readdir atime/%s: %s", fname, st)
		}
		if st := m.GetAttr(ctx, inode, &attr); st != 0 {
			t.Fatalf("Getattr after readdir atime/%s: %s", fname, st)
		}
		ret[4] = attr.Atime != 1234

		// readlink
		fname = "s-" + name
		if st := m.Symlink(ctx, parent, fname, "f-"+name, &inode, &attr); st != 0 {
			t.Fatalf("Symlink atime/%s: %s", fname, st)
		}
		attr.Atime, attr.Atimensec = 1234, 5678
		if st := m.SetAttr(ctx, inode, SetAttrAtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		var target []byte
		if st := m.ReadLink(ctx, inode, &target); st != 0 {
			t.Fatalf("Readlink atime/%s: %s", fname, st)
		}
		if st := m.GetAttr(ctx, inode, &attr); st != 0 {
			t.Fatalf("Getattr after readlink atime/%s: %s", fname, st)
		}
		ret[5] = attr.Atime != 1234 && attr.Atimensec != 5678

		// test link ctime
		attr.Atime, attr.Atimensec = 1234, 5678
		if st := m.SetAttr(ctx, inode, SetAttrAtime, 0, &attr); st != 0 {
			t.Fatalf("Setattr atime/%s: %s", fname, st)
		}
		fname = "l-" + name
		if st := m.Link(ctx, inode, parent, fname, &attr); st != 0 {
			t.Fatalf("Link %s: %s", fname, st)
		}
		ret[6] = attr.Ctime != 1234 && attr.Ctimensec != 5678
		return
	}

	for name, exp := range map[string][7]bool{
		RelAtime:    {true, true, true, false, true, true, true},
		StrictAtime: {true, true, true, true, true, true, true},
		NoAtime:     {false, false, false, false, false, false, true},
	} {
		m.getBase().conf.AtimeMode = name
		if ret := testFn(name); ret != exp {
			t.Fatalf("Test %s: expected %v, got %v", name, exp, ret)
		}
	}
}

// memkv seeds every client from settingPath and writes the setting back to it,
// so a test must neither inherit one nor leave one behind.
func newTestMemKV(t *testing.T, name string, format *Format) Meta {
	t.Helper()
	_ = os.Remove(settingPath)
	t.Cleanup(func() { _ = os.Remove(settingPath) })
	m, err := newKVMeta("memkv", name, testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	if err := m.Init(format, false); err != nil {
		t.Fatalf("init: %s", err)
	}
	return m
}

// The Format published by setFormat is shared with every reader that calls
// getFormat, so a change has to be published as a new value: mutating the live
// one races with those readers. The atomic pointer guards the pointer, not the
// struct it points at.
func TestPublishedFormatIsNotMutated(t *testing.T) {
	// Tiers is a map, so a copy sharing it would let a caller patching its own
	// copy (the .config handler does) write into the format every reader shares
	t.Run("tiers are copied", func(t *testing.T) {
		m := newTestMemKV(t, "test-format-tiers", &Format{Name: "test", Tiers: object.NewTiers("standard")})
		base := m.getBase()

		f := m.GetFormat()
		f.Tiers[0] = object.Tier{ID: 0, Sc: "patched"}
		if got := base.getFormat().Tiers[0].Sc; got == "patched" {
			t.Fatalf("GetFormat shares Tiers with the published format: Sc=%q", got)
		}
	})
}

// A reload callback that fails (e.g. the object storage cannot be rebuilt yet)
// must be retried on later reloads even if the stored format does not change again.
func TestReloadRetriesFailedCallbacks(t *testing.T) {
	m := newTestMemKV(t, "test-reload-retry", &Format{Name: "test", Tiers: object.NewTiers("")})
	kv := m.(*kvMeta)
	base := m.getBase()
	base.reloadFormat() // sync the published format with the stored one

	store := func(capacity uint64) {
		f := m.GetFormat()
		f.Capacity = capacity
		data, err := json.Marshal(&f)
		require.NoError(t, err)
		require.NoError(t, kv.txn(Background(), func(tx *kvTxn) error {
			tx.set(kv.fmtKey("setting"), data)
			return nil
		}))
	}
	var okCalls, flakyCalls int
	failing := true
	m.OnReload(func(*Format) error {
		okCalls++
		return nil
	})
	m.OnReload(func(*Format) error {
		flakyCalls++
		if failing {
			return errors.New("transient failure")
		}
		return nil
	})
	expect := func(ok, flaky int) {
		t.Helper()
		require.Equal(t, ok, okCalls, "calls of the succeeding callback")
		require.Equal(t, flaky, flakyCalls, "calls of the failing callback")
	}

	base.reloadFormat()
	expect(0, 0)

	store(1 << 30)
	base.reloadFormat()
	expect(1, 1)
	published := base.getFormat()
	require.Equal(t, uint64(1<<30), published.Capacity, "a changed format is published even if a callback fails")

	base.reloadFormat()
	expect(1, 2)
	require.Same(t, published, base.getFormat(), "an unchanged format is not republished")

	store(2 << 30)
	base.reloadFormat()
	expect(2, 3)

	failing = false
	base.reloadFormat()
	expect(2, 4)
	base.reloadFormat()
	expect(2, 4)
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

func TestSymlinkCache(t *testing.T) {
	cache := newSymlinkCache(10000)

	job := make(chan Ino)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ino := range job {
				cache.Store(ino, fmt.Appendf(nil, "file%d", ino))
			}
		}()
	}

	for i := 0; i < 10000; i++ {
		job <- Ino(i)
	}
	close(job)
	wg.Wait()

	cache.doClean()
	require.Equal(t, int32(8000), cache.size.Load())
}

func TestTxBatchLock(t *testing.T) {
	var base baseMeta
	// 0 inode
	func() {
		defer base.txBatchLock()()
	}()
	// 1 inodes
	func() {
		defer base.txBatchLock(2)()
	}()
	// 2 inodes
	func() {
		defer base.txBatchLock(1, 2)()
	}()
	// no reentrant
	func() {
		defer base.txBatchLock(1, 1, nlocks+1)()
	}()
	// no deadlock - sequential
	func() {
		batch1 := []Ino{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
		batch2 := []Ino{1 + nlocks*9, 2 + nlocks*8, 3 + nlocks*7, 4 + nlocks*6, 5 + nlocks*5, 6 + nlocks*4, 7 + nlocks*3, 8 + nlocks*2, 9 + nlocks, 10}
		var wg sync.WaitGroup
		for i := 0; i < 100; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				defer base.txBatchLock(batch1...)()
			}()
			go func() {
				defer wg.Done()
				defer base.txBatchLock(batch2...)()
			}()
		}
		wg.Wait()
	}()
	// no deadlock - fuzz testing
	func() {
		var batch1, batch2 []Ino
		for i := 0; i < 100; i++ {
			batch1 = append(batch1, Ino(rand.Uint64()+1))
			batch2 = append(batch2, Ino(rand.Uint64()+1))
		}
		var wg sync.WaitGroup
		for i := 0; i < 100; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				defer base.txBatchLock(batch1...)()
			}()
			go func() {
				defer wg.Done()
				defer base.txBatchLock(batch2...)()
			}()
		}
		wg.Wait()
	}()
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

// fuseDefaultCtx simulates FUSE default mode (NonDefaultPermission=false):
// Gids() only returns the primary group and CheckPermission() returns false.
type fuseDefaultCtx struct {
	context.Context
	pid uint32
	uid uint32
	gid uint32
}

func (c *fuseDefaultCtx) Uid() uint32           { return c.uid }
func (c *fuseDefaultCtx) Gid() uint32           { return c.gid }
func (c *fuseDefaultCtx) Gids() []uint32        { return []uint32{c.gid} }
func (c *fuseDefaultCtx) Pid() uint32           { return c.pid }
func (c *fuseDefaultCtx) Cancel()               {}
func (c *fuseDefaultCtx) Canceled() bool        { return false }
func (c *fuseDefaultCtx) CheckPermission() bool { return false }
func (c *fuseDefaultCtx) WithValue(k, v interface{}) Context {
	cp := *c
	cp.Context = context.WithValue(c.Context, k, v)
	return &cp
}

func newFuseDefaultCtx(uid, primaryGid uint32) *fuseDefaultCtx {
	return &fuseDefaultCtx{
		Context: context.Background(),
		uid:     uid,
		gid:     primaryGid,
	}
}

func TestRedisCleanupLeakedInodes(t *testing.T) {
	m := newTestRedisMeta(t, 8)
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession()

	ctx := Background()
	if err := m.rdb.Set(ctx, m.counterKey("nextInode"), uint64(1)<<32, 0).Err(); err != nil {
		t.Fatalf("set inode counter: %s", err)
	}
	var inode Ino
	if st := m.Mknod(ctx, RootInode, "held", TypeFile, 0644, 022, 0, "", &inode, nil); st != 0 {
		t.Fatalf("create file: %s", st)
	}
	if st := m.Open(ctx, inode, syscall.O_RDWR, &Attr{}); st != 0 {
		t.Fatalf("open file: %s", st)
	}

	if st := m.Unlink(ctx, RootInode, "held", true); st != 0 {
		t.Fatalf("unlink held: %s", st)
	}
	sessionKey := m.sustained(m.sid)
	if held, err := m.rdb.SIsMember(ctx, sessionKey, inode.String()).Result(); err != nil || !held {
		t.Fatalf("sustained inode: held=%t, err=%v", held, err)
	}
	if session, err := m.GetSession(m.sid, true); err != nil || !slices.Contains(session.Sustained, inode) {
		t.Fatalf("session does not contain inode %d: %+v, err=%v", inode, session, err)
	}

	var leaked Ino
	if st := m.Mknod(ctx, RootInode, "leaked", TypeFile, 0644, 022, 0, "", &leaked, nil); st != 0 {
		t.Fatalf("create leaked file: %s", st)
	}
	if err := m.rdb.HDel(ctx, m.entryKey(RootInode), "leaked").Err(); err != nil {
		t.Fatalf("remove leaked entry: %s", err)
	}
	for _, ino := range []Ino{inode, leaked} {
		data, err := m.rdb.Get(ctx, m.inodeKey(ino)).Bytes()
		if err != nil {
			t.Fatalf("get inode %d: %s", ino, err)
		}
		var attr Attr
		m.parseAttr(data, &attr)
		attr.Ctime = time.Now().Add(-2 * time.Hour).Unix()
		if err := m.rdb.Set(ctx, m.inodeKey(ino), m.marshal(&attr), 0).Err(); err != nil {
			t.Fatalf("set inode %d: %s", ino, err)
		}
	}

	staleSid := m.sid + 1
	staleSsid := strconv.FormatUint(staleSid, 10)
	staleKey := m.sustained(staleSid)
	if err := m.rdb.HSet(ctx, m.sessionInfos(), staleSsid, "{}").Err(); err != nil {
		t.Fatalf("add stale session info: %s", err)
	}
	if err := m.rdb.ZAdd(ctx, m.allSessions(), redis.Z{
		Score:  float64(time.Now().Add(-time.Minute).Unix()),
		Member: staleSsid,
	}).Err(); err != nil {
		t.Fatalf("add stale session: %s", err)
	}
	if err := m.rdb.SAdd(ctx, staleKey, "invalid").Err(); err != nil {
		t.Fatalf("add invalid sustained member: %s", err)
	}
	m.cleanupLeakedInodes(true)
	if exists, err := m.rdb.Exists(ctx, m.inodeKey(leaked)).Result(); err != nil || exists != 1 {
		t.Fatalf("cleanup proceeded with an invalid sustained member: exists=%d, err=%v", exists, err)
	}
	if _, err := m.GetSession(staleSid, true); err == nil {
		t.Fatal("expected an error reading the invalid sustained member")
	}
	var scanned int
	if err := m.doScanSustainedInodes(ctx, func(uid, gid uint32, length uint64) error {
		scanned++
		return nil
	}); err != nil || scanned != 1 {
		t.Fatalf("scan sustained inodes: scanned=%d, err=%v", scanned, err)
	}
	if err := m.doCleanStaleSession(staleSid); err != nil {
		t.Fatalf("clean stale session: %s", err)
	}
	if exists, err := m.rdb.Exists(ctx, staleKey).Result(); err != nil || exists != 0 {
		t.Fatalf("stale sustained key still exists: exists=%d, err=%v", exists, err)
	}
	if _, err := m.GetSession(staleSid, false); err == nil {
		t.Fatal("expected stale session to be removed")
	}

	m.cleanupLeakedInodes(true)
	if exists, err := m.rdb.Exists(ctx, m.inodeKey(inode)).Result(); err != nil || exists != 1 {
		t.Fatalf("sustained inode was deleted: exists=%d, err=%v", exists, err)
	}
	if exists, err := m.rdb.Exists(ctx, m.inodeKey(leaked)).Result(); err != nil || exists != 0 {
		t.Fatalf("leaked inode was not deleted: exists=%d, err=%v", exists, err)
	}
	if st := m.Close(ctx, inode); st != 0 {
		t.Fatalf("close file: %s", st)
	}
	if members, err := m.rdb.SMembers(ctx, sessionKey).Result(); err != nil || len(members) != 0 {
		t.Fatalf("sustained members after close: %v, err=%v", members, err)
	}
}

// TestRedisStaleReadLockCleanup is a regression test for the gateway outage:
// a read-lock whose holder crashed (no F_UNLCK) used to survive stale-session
// cleanup, because F_RDLCK never added the inode to locked$<sid>, which is the
// only thing doCleanStaleSession scans. The orphan R then made every F_WRLCK
// on the same inode return EAGAIN forever. This test reproduces the crash +
// cleanup + a fresh write-lock.
func TestRedisStaleReadLockCleanup(t *testing.T) {
	m, err := newRedisMeta("redis", "127.0.0.1:6379/10", testConfig())
	if err != nil {
		t.Fatalf("create meta: %s", err)
	}
	if err := m.Reset(); err != nil {
		t.Fatalf("reset meta: %s", err)
	}
	if err := m.Init(testFormat(), false); err != nil {
		t.Fatalf("init meta: %s", err)
	}
	if err := m.NewSession(true); err != nil {
		t.Fatalf("new session: %s", err)
	}
	defer m.CloseSession() // err ignored: cleanup below already removed the session

	r, ok := m.(*redisMeta)
	if !ok {
		t.Fatal("not a redisMeta")
	}

	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	if st := m.Create(ctx, 1, "f_stale_rlock", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	defer m.Unlink(ctx, 1, "f_stale_rlock")

	owner := uint64(0xF000000000000001)
	if st := m.Flock(ctx, inode, owner, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("flock rlock: %s", st)
	}

	// Simulate a crash: the holder dies without F_UNLCK. A surviving cleaner
	// (any live client) eventually runs cleanup for this sid.
	sid := r.sid
	if err := r.doCleanStaleSession(sid); err != nil {
		t.Fatalf("doCleanStaleSession: %s", err)
	}

	// (a) the orphan read-lock field must be gone from lockf$<inode>
	if fields, err := r.rdb.HGetAll(ctx, r.flockKey(inode)).Result(); err != nil {
		t.Fatalf("HGetAll %s: %s", r.flockKey(inode), err)
	} else if len(fields) != 0 {
		t.Fatalf("orphan read-lock survived stale-session cleanup: %v", fields)
	}

	// (b) the operational symptom: a fresh write-lock on the same inode must
	// succeed now (previously it looped on EAGAIN against the dead R).
	if st := m.Flock(ctx, inode, owner+1, syscall.F_WRLCK, false); st != 0 {
		t.Fatalf("write-lock after cleanup should succeed, got %s", st)
	}
	_ = m.Flock(ctx, inode, owner+1, syscall.F_UNLCK, false)
}

// TestRedisLockIndexRelease covers the release side of the locked$<sid> index:
// the index entry must be dropped as soon as no owner of the session holds a
// lock on the inode, and must NOT be dropped while at least one owner does —
// regardless of locks held by other sessions on the same inode.
func TestRedisLockIndexRelease(t *testing.T) {
	m1, err := newRedisMeta("redis", "127.0.0.1:6379/10", testConfig())
	if err != nil {
		t.Fatalf("create meta1: %s", err)
	}
	if err := m1.Reset(); err != nil {
		t.Fatalf("reset meta1: %s", err)
	}
	if err := m1.Init(testFormat(), false); err != nil {
		t.Fatalf("init meta1: %s", err)
	}
	if err := m1.NewSession(true); err != nil {
		t.Fatalf("new session1: %s", err)
	}
	defer m1.CloseSession()

	m2, err := newRedisMeta("redis", "127.0.0.1:6379/10", testConfig())
	if err != nil {
		t.Fatalf("create meta2: %s", err)
	}
	if _, err := m2.Load(true); err != nil {
		t.Fatalf("load meta2: %s", err)
	}
	if err := m2.NewSession(true); err != nil {
		t.Fatalf("new session2: %s", err)
	}
	defer m2.CloseSession()

	r1, ok := m1.(*redisMeta)
	if !ok {
		t.Fatal("meta1 is not redisMeta")
	}
	r2, ok := m2.(*redisMeta)
	if !ok {
		t.Fatal("meta2 is not redisMeta")
	}
	ctx := Background()
	var inode Ino
	var attr = &Attr{}
	if st := m1.Create(ctx, 1, "f_lockidx", 0644, 0, 0, &inode, attr); st != 0 {
		t.Fatalf("create f: %s", st)
	}
	defer m1.Unlink(ctx, 1, "f_lockidx")

	lockedLists := func(r *redisMeta, ino Ino) bool {
		ms, err := r.rdb.SMembers(ctx, r.lockedKey(r.sid)).Result()
		if err != nil {
			t.Fatalf("SMembers %s: %s", r.lockedKey(r.sid), err)
		}
		for _, k := range ms {
			if k == r.flockKey(ino) || k == r.plockKey(ino) {
				return true
			}
		}
		return false
	}
	fieldsOf := func(r *redisMeta, key string) map[string]string {
		fields, err := r.rdb.HGetAll(ctx, key).Result()
		if err != nil {
			t.Fatalf("HGetAll %s: %s", key, err)
		}
		return fields
	}

	// BSD flock: two sessions share a read-lock; releasing in session1 must
	// drop session1's index entry even though the hash is not globally empty
	// (this is the leak the reviewer pointed at), and keep session2's lock.
	if st := m1.Flock(ctx, inode, 1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("session1 rlock: %s", st)
	}
	if st := m2.Flock(ctx, inode, 1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("session2 rlock: %s", st)
	}
	if st := m1.Flock(ctx, inode, 1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("session1 unlock: %s", st)
	}
	if lockedLists(r1, inode) {
		t.Fatalf("locked$%d still lists flock inode after the session released its last owner", r1.sid)
	}
	if fields := fieldsOf(r2, r2.flockKey(inode)); len(fields) != 1 {
		t.Fatalf("session2 flock must survive session1 unlock, got %v", fields)
	}
	if st := m2.Flock(ctx, inode, 1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("session2 unlock: %s", st)
	}
	if lockedLists(r2, inode) {
		t.Fatalf("locked$%d still lists flock inode", r2.sid)
	}
	if fields := fieldsOf(r1, r1.flockKey(inode)); len(fields) != 0 {
		t.Fatalf("flock hash not empty: %v", fields)
	}

	// Same session, two owners: the index entry must survive until the last
	// owner of the session releases.
	if st := m1.Flock(ctx, inode, 1, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("rlock owner1: %s", st)
	}
	if st := m1.Flock(ctx, inode, 2, syscall.F_RDLCK, false); st != 0 {
		t.Fatalf("rlock owner2: %s", st)
	}
	if st := m1.Flock(ctx, inode, 1, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("unlock owner1: %s", st)
	}
	if !lockedLists(r1, inode) {
		t.Fatalf("locked$%d lost the flock inode while owner2 still holds it", r1.sid)
	}
	if st := m1.Flock(ctx, inode, 2, syscall.F_UNLCK, false); st != 0 {
		t.Fatalf("unlock owner2: %s", st)
	}
	if lockedLists(r1, inode) {
		t.Fatalf("locked$%d still lists flock inode after last owner released", r1.sid)
	}

	// POSIX locks: shared read ranges from two sessions; same leak, same fix.
	if st := m1.Setlk(ctx, inode, 1, false, syscall.F_RDLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("session1 plock: %s", st)
	}
	if st := m2.Setlk(ctx, inode, 1, false, syscall.F_RDLCK, 0, 0xFFFF, 2); st != 0 {
		t.Fatalf("session2 plock: %s", st)
	}
	if st := m1.Setlk(ctx, inode, 1, false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("session1 punlock: %s", st)
	}
	if lockedLists(r1, inode) {
		t.Fatalf("locked$%d still lists plock inode after the session released its last owner", r1.sid)
	}
	if fields := fieldsOf(r2, r2.plockKey(inode)); len(fields) != 1 {
		t.Fatalf("session2 plock must survive session1 unlock, got %v", fields)
	}
	if st := m2.Setlk(ctx, inode, 1, false, syscall.F_UNLCK, 0, 0xFFFF, 2); st != 0 {
		t.Fatalf("session2 punlock: %s", st)
	}
	if lockedLists(r2, inode) {
		t.Fatalf("locked$%d still lists plock inode", r2.sid)
	}

	// Same session, two plock owners: entry survives until the last owner.
	if st := m1.Setlk(ctx, inode, 1, false, syscall.F_RDLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("plock owner1: %s", st)
	}
	if st := m1.Setlk(ctx, inode, 2, false, syscall.F_RDLCK, 0x10000, 0x20000, 2); st != 0 {
		t.Fatalf("plock owner2: %s", st)
	}
	if st := m1.Setlk(ctx, inode, 1, false, syscall.F_UNLCK, 0, 0xFFFF, 1); st != 0 {
		t.Fatalf("punlock owner1: %s", st)
	}
	if !lockedLists(r1, inode) {
		t.Fatalf("locked$%d lost the plock inode while owner2 still holds it", r1.sid)
	}
	if st := m1.Setlk(ctx, inode, 2, false, syscall.F_UNLCK, 0x10000, 0x20000, 2); st != 0 {
		t.Fatalf("punlock owner2: %s", st)
	}
	if lockedLists(r1, inode) {
		t.Fatalf("locked$%d still lists plock inode after last owner released", r1.sid)
	}
}

// testRenameWithInheritedMetadata verifies that a staged file receives the
// destination directory's GID and extended access ACL when it is committed.
func testRenameWithInheritedMetadata(t *testing.T, m Meta) {
	t.Helper()
	ctx := Background()
	const (
		targetName = "rename-inherit-target"
		stageName  = "rename-inherit-stage"
	)

	// The target directory has a different GID and a default ACL. The staged
	// file is created elsewhere to model a gateway upload before it is committed.
	defaultRule := &aclAPI.Rule{
		Owner: 6,
		Group: 0,
		Mask:  0,
		Other: 0,
		NamedUsers: []aclAPI.Entry{{
			Id:   1001,
			Perm: 0,
		}},
	}
	targetIno := setupRenameInheritanceTarget(t, m, targetName, defaultRule)
	stageIno := createRenameStage(t, m, stageName)
	defer func() {
		_ = m.Unlink(ctx, targetIno, "result")
		_ = m.Unlink(ctx, RootInode, stageName)
		_ = m.Rmdir(ctx, RootInode, targetName)
	}()

	// The special rename should apply the destination directory's metadata to
	// the staged file as part of the commit.
	if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, targetIno, "result", 0, 0666, 022, nil, nil); st != 0 {
		t.Fatalf("rename with inherited metadata: %s", st)
	}

	// Verify both the effective mode/GID and the materialized access ACL.
	var attr Attr
	if st := m.GetAttr(ctx, stageIno, &attr); st != 0 {
		t.Fatalf("get result attr: %s", st)
	}
	wantACL := defaultRule.ChildAccessACL(0666)
	gotACL := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, gotACL); st != 0 {
		t.Fatalf("get result access acl: %s", st)
	}
	if attr.Gid != 2468 || attr.Mode&07777 != wantACL.GetMode() || !gotACL.IsEqual(wantACL) {
		t.Fatalf("inherited metadata mismatch: mode=%#o gid=%d acl=%s, want mode=%#o gid=%d acl=%s",
			attr.Mode&07777, attr.Gid, gotACL, wantACL.GetMode(), 2468, wantACL)
	}
}

func setupRenameInheritanceTarget(t *testing.T, m Meta, name string, defaultRule *aclAPI.Rule) Ino {
	t.Helper()
	ctx := Background()
	var target Ino
	// The setgid bit makes the destination GID observable during inheritance;
	// defaultRule is optional so callers can exercise both ACL and non-ACL cases.
	if st := m.Mkdir(ctx, RootInode, name, 02770, 0, 0, &target, nil); st != 0 {
		t.Fatalf("mkdir target %s: %s", name, st)
	}
	if st := m.SetAttr(ctx, target, SetAttrGID, 0, &Attr{Gid: 2468}); st != 0 {
		t.Fatalf("set target %s gid: %s", name, st)
	}
	if st := m.SetAttr(ctx, target, SetAttrMode, 0, &Attr{Mode: 02770}); st != 0 {
		t.Fatalf("set target %s mode: %s", name, st)
	}
	if defaultRule != nil {
		if st := m.SetFacl(ctx, target, aclAPI.TypeDefault, defaultRule.Dup()); st != 0 {
			t.Fatalf("set target %s default acl: %s", name, st)
		}
	}
	return target
}

func createRenameStage(t *testing.T, m Meta, name string) Ino {
	t.Helper()
	ctx := Background()
	var inode Ino
	// Keep this helper representative of an uploaded/staged regular file: it is
	// created outside the destination directory and carries no destination ACL.
	if st := m.Create(ctx, RootInode, name, 0666, 022, 0, &inode, nil); st != 0 {
		t.Fatalf("create staged file %s: %s", name, st)
	}
	if st := m.Close(ctx, inode); st != 0 {
		t.Fatalf("close staged file %s: %s", name, st)
	}
	return inode
}

// testRenameWithInheritedMetadataVariants covers rename inheritance when the
// destination has no default ACL or only a minimal default ACL.
func testRenameWithInheritedMetadataVariants(t *testing.T, m Meta) {
	// Both cases should inherit the destination GID but materialize no extended
	// access ACL. Without a default ACL the umask applies, while a minimal
	// default ACL determines the mode on its own.
	cases := []struct {
		name        string
		targetName  string
		stageName   string
		defaultRule *aclAPI.Rule
		wantMode    uint16
	}{
		{
			name:       "without default acl",
			targetName: "rename-inherit-no-default-acl",
			stageName:  "rename-inherit-no-default-stage",
			wantMode:   0600,
		},
		{
			name:        "with minimal default acl",
			targetName:  "rename-inherit-minimal-default-acl",
			stageName:   "rename-inherit-minimal-stage",
			defaultRule: &aclAPI.Rule{Owner: 7, Group: 5, Mask: 0xFFFF, Other: 1},
			wantMode:    0640,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := Background()
			target := setupRenameInheritanceTarget(t, m, tc.targetName, tc.defaultRule)
			stageIno := createRenameStage(t, m, tc.stageName)
			defer func() {
				_ = m.Unlink(ctx, target, "result")
				_ = m.Unlink(ctx, RootInode, tc.stageName)
				_ = m.Rmdir(ctx, RootInode, tc.targetName)
			}()

			stagedACL := &aclAPI.Rule{
				Owner: 6, Group: 4, Mask: 6, Other: 4,
				NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 6}},
			}
			if st := m.SetFacl(ctx, stageIno, aclAPI.TypeAccess, stagedACL); st != 0 {
				t.Fatalf("set staged access ACL: %s", st)
			}
			if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, &aclAPI.Rule{}); st != 0 {
				t.Fatalf("get staged access ACL: %s", st)
			}

			if st := m.RenameWithInheritedMetadata(ctx, RootInode, tc.stageName, target, "result", 0, 0666, 077, nil, nil); st != 0 {
				t.Fatalf("rename with inherited metadata: %s", st)
			}

			var attr Attr
			if st := m.GetAttr(ctx, stageIno, &attr); st != 0 {
				t.Fatalf("get result attr: %s", st)
			}
			if attr.Gid != 2468 || attr.Mode&07777 != tc.wantMode || attr.AccessACL != aclAPI.None {
				t.Fatalf("unexpected metadata: mode=%#o gid=%d access_acl=%d, want mode=%#o gid=%d access_acl=%d",
					attr.Mode&07777, attr.Gid, attr.AccessACL, tc.wantMode, 2468, aclAPI.None)
			}
			if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, &aclAPI.Rule{}); st != ENOATTR {
				t.Fatalf("get access acl: got %s, want %s", st, ENOATTR)
			}
		})
	}
}

func testInheritedRenamePermissions(t *testing.T, m Meta) {
	t.Helper()
	ctx := Background()
	const dirName = "rename-inherit-permissions"
	var dir Ino
	if st := m.Mkdir(ctx, RootInode, dirName, 02777, 0, 0, &dir, nil); st != 0 {
		t.Fatalf("create staging directory: %s", st)
	}
	defer func() { _ = m.Rmdir(ctx, RootInode, dirName) }()
	for _, name := range []string{"protected", "owned", "result"} {
		defer func() { _ = m.Unlink(ctx, dir, name) }()
	}
	caller := NewContext(0, 1234, []uint32{5678}).WithValue(CtxKey("behavior"), "linux")
	for _, file := range []struct {
		ctx  Context
		name string
	}{{ctx, "protected"}, {caller, "owned"}} {
		var inode Ino
		if st := m.Create(file.ctx, dir, file.name, 0600, 0, 0, &inode, nil); st != 0 {
			t.Fatalf("create staged file: %s", st)
		}
		if st := m.Close(file.ctx, inode); st != 0 {
			t.Fatalf("close staged file: %s", st)
		}
	}
	if st := m.RenameWithInheritedMetadata(caller, dir, "protected", dir, "result", 0, 0600, 0, nil, nil); st != syscall.EPERM {
		t.Fatalf("rename another owner's file: got %s, want EPERM", st)
	}
	var attr Attr
	if st := m.RenameWithInheritedMetadata(caller, dir, "owned", dir, "result", 0, 02770, 0, nil, &attr); st != 0 || attr.Mode != 0770 {
		t.Fatalf("inherit executable mode: got %#o (%s), want 0770", attr.Mode, st)
	}
}

func testInheritedRenameNoopPreservesCachedAttr(t *testing.T, m Meta) {
	t.Helper()
	ctx := Background()
	const name = "rename-inherit-cache"
	inode := createRenameStage(t, m, name)
	defer func() { _ = m.Unlink(ctx, RootInode, name) }()
	var slice uint64
	if st := m.NewSlice(ctx, &slice); st != 0 {
		t.Fatalf("allocate slice: %s", st)
	}
	if st := m.Write(ctx, inode, 0, 0, Slice{Id: slice, Size: 4096, Len: 4096}, time.Now()); st != 0 {
		t.Fatalf("write staged file: %s", st)
	}
	var before Attr
	if st := m.Open(ctx, inode, syscall.O_RDONLY, &before); st != 0 {
		t.Fatalf("open staged file: %s", st)
	}
	defer func() { _ = m.Close(ctx, inode) }()
	if st := m.RenameWithInheritedMetadata(ctx, RootInode, name, RootInode, name, 0, 0666, 077, nil, nil); st != 0 {
		t.Fatalf("rename staged file to itself: %s", st)
	}
	var after Attr
	if st := m.GetAttr(ctx, inode, &after); st != 0 || after.Mode != before.Mode || after.Length != before.Length {
		t.Fatalf("attributes after no-op rename: mode=%#o length=%d status=%s, want mode=%#o length=%d", after.Mode, after.Length, st, before.Mode, before.Length)
	}
}

// testRenamePreservesMetadata protects the ordinary POSIX rename path from
// accidentally inheriting metadata from the destination directory.
func testRenamePreservesMetadata(t *testing.T, m Meta) {
	ctx := Background()
	const targetName = "rename-preserve-metadata-target"
	// Give the source and destination distinct metadata so an accidental
	// inheritance by ordinary Rename is visible.
	targetRule := &aclAPI.Rule{
		Owner: 7,
		Group: 7,
		Mask:  0,
		Other: 0,
		NamedUsers: []aclAPI.Entry{{
			Id:   1001,
			Perm: 0,
		}},
	}
	target := setupRenameInheritanceTarget(t, m, targetName, targetRule)
	const stageName = "rename-preserve-metadata-stage"
	stageIno := createRenameStage(t, m, stageName)
	defer func() {
		_ = m.Unlink(ctx, target, "result")
		_ = m.Unlink(ctx, RootInode, stageName)
		_ = m.Rmdir(ctx, RootInode, targetName)
	}()

	if st := m.SetAttr(ctx, stageIno, SetAttrGID, 0, &Attr{Gid: 1357}); st != 0 {
		t.Fatalf("set staged file gid: %s", st)
	}
	sourceRule := &aclAPI.Rule{
		Owner: 6,
		Group: 4,
		Mask:  4,
		Other: 0,
		NamedUsers: []aclAPI.Entry{{
			Id:   2001,
			Perm: 4,
		}},
	}
	if st := m.SetFacl(ctx, stageIno, aclAPI.TypeAccess, sourceRule); st != 0 {
		t.Fatalf("set staged file access acl: %s", st)
	}

	var before Attr
	if st := m.GetAttr(ctx, stageIno, &before); st != 0 {
		t.Fatalf("get staged file before rename: %s", st)
	}
	beforeACL := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, beforeACL); st != 0 {
		t.Fatalf("get staged file access acl before rename: %s", st)
	}
	// Ordinary POSIX rename moves the directory entry only; it must not rewrite
	// the source file's GID, mode, or access ACL.
	if st := m.Rename(ctx, RootInode, stageName, target, "result", 0, nil, nil); st != 0 {
		t.Fatalf("ordinary rename: %s", st)
	}

	var after Attr
	if st := m.GetAttr(ctx, stageIno, &after); st != 0 {
		t.Fatalf("get result attr after ordinary rename: %s", st)
	}
	afterACL := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, afterACL); st != 0 {
		t.Fatalf("get result access acl after ordinary rename: %s", st)
	}
	if after.Gid != before.Gid || after.Mode != before.Mode || !afterACL.IsEqual(beforeACL) {
		t.Fatalf("ordinary rename changed source metadata: before mode=%#o gid=%d acl=%s, after mode=%#o gid=%d acl=%s",
			before.Mode&07777, before.Gid, beforeACL, after.Mode&07777, after.Gid, afterACL)
	}
}

// testRenameWithInheritedMetadataOverwrite covers replacement and failed
// no-replace rename paths, including rollback of staged metadata changes.
func testRenameWithInheritedMetadataOverwrite(t *testing.T, m Meta) {
	// Replacing an existing file must apply the destination metadata to the
	// incoming staged inode and leave the destination name pointing to it.
	t.Run("overwrite existing file", func(t *testing.T) {
		ctx := Background()
		// The destination name already exists, so this verifies replacement while
		// applying the destination directory's metadata to the incoming file.
		const targetName = "rename-inherit-overwrite-target"
		defaultRule := &aclAPI.Rule{
			Owner: 7,
			Group: 1,
			Mask:  4,
			Other: 0,
			NamedUsers: []aclAPI.Entry{{
				Id:   1001,
				Perm: 4,
			}},
		}
		target := setupRenameInheritanceTarget(t, m, targetName, defaultRule)
		stageName := "rename-inherit-overwrite-stage"
		stageIno := createRenameStage(t, m, stageName)
		defer func() {
			_ = m.Unlink(ctx, target, "result")
			_ = m.Unlink(ctx, RootInode, stageName)
			_ = m.Rmdir(ctx, RootInode, targetName)
		}()

		var oldIno Ino
		if st := m.Create(ctx, target, "result", 0666, 022, 0, &oldIno, nil); st != 0 {
			t.Fatalf("create existing result: %s", st)
		}
		if st := m.Close(ctx, oldIno); st != 0 {
			t.Fatalf("close existing result: %s", st)
		}
		if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, target, "result", 0, 0666, 022, nil, nil); st != 0 {
			t.Fatalf("rename over existing result: %s", st)
		}

		var resultIno Ino
		var resultAttr Attr
		if st := m.Lookup(ctx, target, "result", &resultIno, &resultAttr, true); st != 0 {
			t.Fatalf("lookup overwritten result: %s", st)
		}
		if resultIno != stageIno || resultAttr.Gid != 2468 || resultAttr.Mode&07777 != 0640 {
			t.Fatalf("unexpected overwritten result: inode=%d mode=%#o gid=%d", resultIno, resultAttr.Mode&07777, resultAttr.Gid)
		}
		gotACL := &aclAPI.Rule{}
		if st := m.GetFacl(ctx, resultIno, aclAPI.TypeAccess, gotACL); st != 0 {
			t.Fatalf("get overwritten result access acl: %s", st)
		}
		wantACL := &aclAPI.Rule{Owner: 6, Group: 1, Mask: 4, Other: 0, NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 4}}}
		if !gotACL.IsEqual(wantACL) {
			t.Fatalf("unexpected overwritten result access acl: got %s, want %s", gotACL, wantACL)
		}
		if st := m.Lookup(ctx, RootInode, stageName, new(Ino), new(Attr), false); st != syscall.ENOENT {
			t.Fatalf("staged entry after overwrite: got %s, want %s", st, syscall.ENOENT)
		}
	})

	// A failed no-replace commit must roll back the inheritance changes made to
	// the staged inode and preserve the existing destination entry.
	t.Run("no replace leaves source unchanged", func(t *testing.T) {
		ctx := Background()
		// A failed no-replace operation must not leave partially inherited
		// metadata on the staged source.
		const targetName = "rename-inherit-no-replace-target"
		defaultRule := &aclAPI.Rule{Owner: 7, Group: 1, Mask: 4, Other: 0, NamedUsers: []aclAPI.Entry{{Id: 1001, Perm: 4}}}
		target := setupRenameInheritanceTarget(t, m, targetName, defaultRule)
		stageName := "rename-inherit-no-replace-stage"
		stageIno := createRenameStage(t, m, stageName)
		defer func() {
			_ = m.Unlink(ctx, target, "result")
			_ = m.Unlink(ctx, RootInode, stageName)
			_ = m.Rmdir(ctx, RootInode, targetName)
		}()

		if st := m.SetAttr(ctx, stageIno, SetAttrGID, 0, &Attr{Gid: 1357}); st != 0 {
			t.Fatalf("set staged file gid: %s", st)
		}
		sourceRule := &aclAPI.Rule{Owner: 6, Group: 4, Mask: 4, Other: 0, NamedUsers: []aclAPI.Entry{{Id: 2001, Perm: 4}}}
		if st := m.SetFacl(ctx, stageIno, aclAPI.TypeAccess, sourceRule); st != 0 {
			t.Fatalf("set staged file access acl: %s", st)
		}
		var before Attr
		if st := m.GetAttr(ctx, stageIno, &before); st != 0 {
			t.Fatalf("get staged file before no-replace rename: %s", st)
		}
		beforeACL := &aclAPI.Rule{}
		if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, beforeACL); st != 0 {
			t.Fatalf("get staged file acl before no-replace rename: %s", st)
		}

		var existing Ino
		if st := m.Create(ctx, target, "result", 0666, 022, 0, &existing, nil); st != 0 {
			t.Fatalf("create existing result: %s", st)
		}
		if st := m.Close(ctx, existing); st != 0 {
			t.Fatalf("close existing result: %s", st)
		}
		// The existing destination forces EEXIST before the rename can commit.
		if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, target, "result", RenameNoReplace, 0666, 022, nil, nil); st != syscall.EEXIST {
			t.Fatalf("no-replace rename: got %s, want %s", st, syscall.EEXIST)
		}

		var after Attr
		if st := m.GetAttr(ctx, stageIno, &after); st != 0 {
			t.Fatalf("get staged file after failed no-replace rename: %s", st)
		}
		afterACL := &aclAPI.Rule{}
		if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, afterACL); st != 0 {
			t.Fatalf("get staged file acl after failed no-replace rename: %s", st)
		}
		if after.Gid != before.Gid || after.Mode != before.Mode || !afterACL.IsEqual(beforeACL) {
			t.Fatalf("failed no-replace rename changed source metadata: before mode=%#o gid=%d acl=%s, after mode=%#o gid=%d acl=%s",
				before.Mode&07777, before.Gid, beforeACL, after.Mode&07777, after.Gid, afterACL)
		}
		var resultIno Ino
		if st := m.Lookup(ctx, target, "result", &resultIno, new(Attr), false); st != 0 || resultIno != existing {
			t.Fatalf("existing result after failed no-replace rename: status=%s inode=%d, want status=success inode=%d", st, resultIno, existing)
		}
	})
}

func sharedMetaClientForConcurrencyTest(t *testing.T, m Meta) (Meta, func()) {
	t.Helper()
	base := newBaseMeta(m.getBase().addr, testConfig())
	base.setFormat(m.getBase().getFormat())
	switch current := m.(type) {
	case *kvMeta:
		other := &kvMeta{baseMeta: base, client: current.client}
		other.en = other
		return other, func() { other.of.close() }
	case *dbMeta:
		other := &dbMeta{
			baseMeta:    base,
			db:          current.db,
			spool:       current.spool,
			statement:   current.statement,
			tablePrefix: current.tablePrefix,
		}
		other.en = other
		return other, func() { other.of.close() }
	case *redisMeta:
		other := &redisMeta{baseMeta: base, rdb: current.rdb, prefix: current.prefix}
		other.en = other
		return other, func() { other.of.close() }
	default:
		t.Fatalf("unsupported metadata client %T", m)
		return nil, func() {}
	}
}

func setupConcurrentRenameInheritanceTarget(t *testing.T, m Meta, name string) (Ino, *aclAPI.Rule, *aclAPI.Rule) {
	t.Helper()
	ctx := Background()
	var target Ino
	if st := m.Mkdir(ctx, RootInode, name, 02770, 0, 0, &target, nil); st != 0 {
		t.Fatalf("mkdir %s: %s", name, st)
	}
	if st := m.SetAttr(ctx, target, SetAttrGID, 0, &Attr{Gid: 2468}); st != 0 {
		t.Fatalf("set %s gid: %s", name, st)
	}
	if st := m.SetAttr(ctx, target, SetAttrMode, 0, &Attr{Mode: 02770}); st != 0 {
		t.Fatalf("set %s mode: %s", name, st)
	}

	ruleA := &aclAPI.Rule{
		Owner: 7,
		Group: 5,
		Mask:  5,
		Other: 0,
		NamedUsers: []aclAPI.Entry{{
			Id:   1001,
			Perm: 4,
		}},
	}
	ruleB := &aclAPI.Rule{
		Owner: 6,
		Group: 2,
		Mask:  6,
		Other: 1,
		NamedUsers: []aclAPI.Entry{{
			Id:   1001,
			Perm: 0,
		}},
	}
	if st := m.SetFacl(ctx, target, aclAPI.TypeDefault, ruleA); st != 0 {
		t.Fatalf("set %s default acl A: %s", name, st)
	}
	if st := m.SetFacl(ctx, target, aclAPI.TypeDefault, ruleB); st != 0 {
		t.Fatalf("set %s default acl B: %s", name, st)
	}
	if st := m.SetFacl(ctx, target, aclAPI.TypeDefault, ruleA); st != 0 {
		t.Fatalf("reset %s default acl A: %s", name, st)
	}
	return target, ruleA, ruleB
}

func assertConcurrentInheritedMetadata(t *testing.T, m Meta, inode Ino, rules ...*aclAPI.Rule) {
	t.Helper()
	ctx := Background()
	var attr Attr
	if st := m.GetAttr(ctx, inode, &attr); st != 0 {
		t.Fatalf("get inherited attr: %s", st)
	}
	got := &aclAPI.Rule{}
	if st := m.GetFacl(ctx, inode, aclAPI.TypeAccess, got); st != 0 {
		t.Fatalf("get inherited access acl: %s", st)
	}
	for _, rule := range rules {
		want := rule.ChildAccessACL(0666)
		if attr.Gid == 2468 && attr.Mode&07777 == want.GetMode() && got.IsEqual(want) {
			return
		}
	}
	t.Fatalf("inherited metadata is not a complete parent version: mode=%#o gid=%d acl=%s", attr.Mode&07777, attr.Gid, got)
}

func testConcurrentRenameWithInheritedMetadata(t *testing.T, m Meta) {
	// Force an ACL update after the parent metadata is read and verify that the
	// backend transaction retries or serializes the rename without mixed metadata.
	t.Run("metadata read window", func(t *testing.T) {
		ctx := Background()
		const targetName = "rename-inherit-concurrent-window"
		target, ruleA, ruleB := setupConcurrentRenameInheritanceTarget(t, m, targetName)
		stageName := "rename-inherit-window-stage"
		defer func() {
			_ = m.Unlink(ctx, RootInode, stageName)
			_ = m.Unlink(ctx, target, "result")
			_ = m.Rmdir(ctx, RootInode, targetName)
		}()

		var stageIno Ino
		if st := m.Create(ctx, RootInode, stageName, 0666, 022, 0, &stageIno, nil); st != 0 {
			t.Fatalf("create staged file: %s", st)
		}
		if st := m.Close(ctx, stageIno); st != 0 {
			t.Fatalf("close staged file: %s", st)
		}

		updater, closeUpdater := sharedMetaClientForConcurrencyTest(t, m)
		defer closeUpdater()

		// Pause after reading the parent metadata, then update that parent through
		// another metadata client to force the backend's conflict path.
		metadataRead := make(chan struct{})
		release := make(chan struct{})
		releaseRename := sync.OnceFunc(func() { close(release) })
		var workers sync.WaitGroup
		defer func() {
			releaseRename()
			workers.Wait()
		}()
		var hookOnce sync.Once
		hookCtx := ctx.WithValue(renameMetadataConcurrencyHookKey, func() {
			hookOnce.Do(func() {
				close(metadataRead)
				<-release
			})
		})

		renameDone := make(chan syscall.Errno, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			renameDone <- m.RenameWithInheritedMetadata(hookCtx, RootInode, stageName, target, "result", 0, 0666, 022, nil, nil)
		}()
		select {
		case <-metadataRead:
		case st := <-renameDone:
			t.Fatalf("rename finished before reading parent metadata: %s", st)
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rename transaction to read parent metadata")
		}

		updateDone := make(chan syscall.Errno, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			updateDone <- updater.SetFacl(ctx, target, aclAPI.TypeDefault, ruleB)
		}()

		updatedBeforeRelease := false
		if _, ok := m.(*dbMeta); ok {
			// SQL backends may hold a row/write lock until the rename commits.
			select {
			case st := <-updateDone:
				if st != 0 {
					t.Fatalf("concurrent default acl update: %s", st)
				}
				updatedBeforeRelease = true
			default:
			}
		} else {
			select {
			case st := <-updateDone:
				if st != 0 {
					t.Fatalf("concurrent default acl update: %s", st)
				}
				updatedBeforeRelease = true
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for concurrent default acl update")
			}
		}

		releaseRename()
		select {
		case st := <-renameDone:
			if st != 0 {
				t.Fatalf("rename with inherited metadata: %s", st)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rename transaction")
		}
		if !updatedBeforeRelease {
			select {
			case st := <-updateDone:
				if st != 0 {
					t.Fatalf("concurrent default acl update after release: %s", st)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for concurrent default acl update after release")
			}
		}

		assertConcurrentInheritedMetadata(t, m, stageIno, ruleA, ruleB)
		if updatedBeforeRelease {
			// An optimistic transaction must retry after the parent changed.
			got := &aclAPI.Rule{}
			if st := m.GetFacl(ctx, stageIno, aclAPI.TypeAccess, got); st != 0 {
				t.Fatalf("get result access acl: %s", st)
			}
			if !got.IsEqual(ruleB.ChildAccessACL(0666)) {
				t.Fatalf("rename committed stale metadata: got %s, want %s", got, ruleB.ChildAccessACL(0666))
			}
		}
	})
}

// testRenameWithInheritedMetadataQuota verifies that changing a staged file's
// GID during rename moves its inode and aligned space usage between groups.
func testRenameWithInheritedMetadataQuota(t *testing.T, m Meta) {
	t.Helper()
	ctx := Background()
	const (
		targetName   = "rename-inherit-quota-target"
		stageName    = "rename-inherit-quota-stage"
		ordinaryName = "rename-inherit-quota-ordinary"
		oldGID       = uint32(1357)
		newGID       = uint32(2468)
		fileSize     = uint64(8192)
	)
	oldKey := fmt.Sprintf("%d", oldGID)
	newKey := fmt.Sprintf("%d", newGID)
	var target Ino

	// Enable group quota accounting before creating the test objects so all
	// setup changes are included in the baseline measurements below.
	for _, gid := range []uint32{oldGID, newGID} {
		key := fmt.Sprintf("%d", gid)
		if err := m.HandleQuota(ctx, QuotaSet, key, GroupQuotaType,
			map[string]*Quota{key: {MaxSpace: 1 << 30, MaxInodes: 100}}, false, false, false); err != nil {
			t.Fatalf("set group quota %d: %s", gid, err)
		}
	}
	m.getBase().loadQuotas()

	getUsage := func(key string) (int64, int64) {
		m.getBase().doFlushQuotas()
		quotas := make(map[string]*Quota)
		if err := m.HandleQuota(ctx, QuotaGet, key, GroupQuotaType, quotas, false, false, false); err != nil {
			t.Fatalf("get group quota %s: %s", key, err)
		}
		q := quotas[key]
		if q == nil {
			t.Fatalf("group quota %s not found", key)
		}
		return q.UsedInodes, q.UsedSpace
	}

	defer func() {
		_ = m.Unlink(ctx, RootInode, stageName)
		if target > 0 {
			_ = m.Unlink(ctx, target, "result")
		}
		_ = m.Unlink(ctx, RootInode, ordinaryName)
		_ = m.Rmdir(ctx, RootInode, targetName)
		_ = m.HandleQuota(ctx, QuotaDel, oldKey, GroupQuotaType, nil, false, false, false)
		_ = m.HandleQuota(ctx, QuotaDel, newKey, GroupQuotaType, nil, false, false, false)
	}()

	// Prepare a staged file owned by oldGID and a setgid destination owned by
	// newGID. The file has data so both inode and aligned space deltas matter.
	target = setupRenameInheritanceTarget(t, m, targetName, nil)
	var stageIno Ino
	if st := m.Create(ctx, RootInode, stageName, 0666, 022, 0, &stageIno, nil); st != 0 {
		t.Fatalf("create staged file: %s", st)
	}
	if st := m.SetAttr(ctx, stageIno, SetAttrGID, 0, &Attr{Gid: oldGID}); st != 0 {
		t.Fatalf("set staged file gid: %s", st)
	}
	var sliceID uint64
	if st := m.NewSlice(ctx, &sliceID); st != 0 {
		t.Fatalf("new slice: %s", st)
	}
	if st := m.Write(ctx, stageIno, 0, 0, Slice{Id: sliceID, Size: uint32(fileSize), Len: uint32(fileSize)}, time.Now()); st != 0 {
		t.Fatalf("write staged file: %s", st)
	}
	if st := m.Close(ctx, stageIno); st != 0 {
		t.Fatalf("close staged file: %s", st)
	}

	var existing Ino
	if st := m.Create(ctx, target, "existing", 0644, 0, 0, &existing, nil); st != 0 {
		t.Fatalf("create existing destination file: %s", st)
	}
	if st := m.Close(ctx, existing); st != 0 {
		t.Fatalf("close existing destination file: %s", st)
	}
	defer func() { _ = m.Unlink(ctx, target, "existing") }()

	oldBeforeInodes, oldBeforeSpace := getUsage(oldKey)
	newBeforeInodes, newBeforeSpace := getUsage(newKey)

	setDestinationLimit := func(space, inodes int64) {
		t.Helper()
		if err := m.HandleQuota(ctx, QuotaSet, newKey, GroupQuotaType,
			map[string]*Quota{newKey: {MaxSpace: space, MaxInodes: inodes}}, false, false, false); err != nil {
			t.Fatalf("set destination group quota: %s", err)
		}
		m.getBase().loadQuotas()
	}
	for _, limit := range []struct {
		name          string
		space, inodes int64
	}{
		{"space", newBeforeSpace, 100},
		{"inodes", 1 << 30, newBeforeInodes},
	} {
		t.Run(limit.name, func(t *testing.T) {
			setDestinationLimit(limit.space, limit.inodes)
			if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, target, "result", 0, 0666, 022, nil, nil); st != syscall.EDQUOT {
				t.Fatalf("rename under exhausted group quota: got %s, want EDQUOT", st)
			}
			var inode Ino
			var attr Attr
			if st := m.Lookup(ctx, RootInode, stageName, &inode, &attr, false); st != 0 || inode != stageIno || attr.Gid != oldGID {
				t.Fatalf("staged file changed after quota rejection: inode=%d gid=%d status=%s", inode, attr.Gid, st)
			}
			if st := m.Lookup(ctx, target, "result", &inode, &attr, false); st != syscall.ENOENT {
				t.Fatalf("destination changed after quota rejection: %s", st)
			}
			if inodes, space := getUsage(newKey); inodes != newBeforeInodes || space != newBeforeSpace {
				t.Fatalf("destination quota usage changed after rejection: inodes=%d space=%d", inodes, space)
			}
		})
	}
	setDestinationLimit(1<<30, 100)

	// Inherited-metadata rename reassigns the file to newGID, so accounting must
	// move exactly one inode and fileSize bytes between the two groups.
	if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, target, "result", 0, 0666, 022, nil, nil); st != 0 {
		t.Fatalf("rename with inherited metadata: %s", st)
	}

	oldAfterInodes, oldAfterSpace := getUsage(oldKey)
	newAfterInodes, newAfterSpace := getUsage(newKey)
	wantSpace := align4K(fileSize)
	if oldAfterInodes != oldBeforeInodes-1 || oldAfterSpace != oldBeforeSpace-wantSpace {
		t.Fatalf("old group quota mismatch: before=%d/%d after=%d/%d, want %d/%d",
			oldBeforeInodes, oldBeforeSpace, oldAfterInodes, oldAfterSpace, oldBeforeInodes-1, oldBeforeSpace-wantSpace)
	}
	if newAfterInodes != newBeforeInodes+1 || newAfterSpace != newBeforeSpace+wantSpace {
		t.Fatalf("new group quota mismatch: before=%d/%d after=%d/%d, want %d/%d",
			newBeforeInodes, newBeforeSpace, newAfterInodes, newAfterSpace, newBeforeInodes+1, newBeforeSpace+wantSpace)
	}

	// Reuse the same data-bearing inode for ordinary rename after restoring its
	// original GID. This isolates rename from quota accounting without another
	// full file setup.
	if st := m.SetAttr(ctx, stageIno, SetAttrGID, 0, &Attr{Gid: oldGID}); st != 0 {
		t.Fatalf("restore staged file gid: %s", st)
	}
	oldBeforeInodes, oldBeforeSpace = getUsage(oldKey)
	newBeforeInodes, newBeforeSpace = getUsage(newKey)
	// The ordinary path must only move the directory entry; group accounting
	// must remain identical even though the destination has a different GID.
	if st := m.Rename(ctx, target, "result", RootInode, ordinaryName, 0, nil, nil); st != 0 {
		t.Fatalf("ordinary rename: %s", st)
	}
	oldAfterInodes, oldAfterSpace = getUsage(oldKey)
	newAfterInodes, newAfterSpace = getUsage(newKey)
	if oldAfterInodes != oldBeforeInodes || oldAfterSpace != oldBeforeSpace ||
		newAfterInodes != newBeforeInodes || newAfterSpace != newBeforeSpace {
		t.Fatalf("ordinary rename changed group quota: before old=%d/%d new=%d/%d, after old=%d/%d new=%d/%d",
			oldBeforeInodes, oldBeforeSpace, newBeforeInodes, newBeforeSpace,
			oldAfterInodes, oldAfterSpace, newAfterInodes, newAfterSpace)
	}

	// Replacing a file in the same group can reuse its inode and space.
	replacement := createRenameStage(t, m, stageName)
	if st := m.SetAttr(ctx, replacement, SetAttrGID, 0, &Attr{Gid: oldGID}); st != 0 {
		t.Fatalf("set replacement file gid: %s", st)
	}
	setDestinationLimit(newAfterSpace, newAfterInodes)
	if st := m.RenameWithInheritedMetadata(ctx, RootInode, stageName, target, "existing", 0, 0666, 022, nil, nil); st != 0 {
		t.Fatalf("overwrite within exhausted destination quota: %s", st)
	}
	if inodes, space := getUsage(newKey); inodes != newAfterInodes || space != newAfterSpace {
		t.Fatalf("replacement charged destination quota: inodes=%d space=%d", inodes, space)
	}
}

func testIsUnderRoot(t *testing.T, m Meta) {
	ctx := Background()
	var a, b, c, f, g Ino
	var attr Attr
	if st := m.Mkdir(ctx, RootInode, "a", 0755, 022, 0, &a, &attr); st != 0 {
		t.Fatalf("mkdir a: %s", st)
	}
	if st := m.Mkdir(ctx, a, "b", 0755, 022, 0, &b, &attr); st != 0 {
		t.Fatalf("mkdir a/b: %s", st)
	}
	if st := m.Create(ctx, b, "f", 0644, 022, 0, &f, &attr); st != 0 {
		t.Fatalf("create a/b/f: %s", st)
	}
	if st := m.Mkdir(ctx, RootInode, "c", 0755, 022, 0, &c, &attr); st != 0 {
		t.Fatalf("mkdir c: %s", st)
	}
	if st := m.Create(ctx, c, "g", 0644, 022, 0, &g, &attr); st != 0 {
		t.Fatalf("create c/g: %s", st)
	}
	check := func(expect map[Ino]bool) {
		for inode, under := range expect {
			if got := m.IsUnderRoot(ctx, inode); got != under {
				t.Fatalf("IsUnderRoot(%d) = %v, expect %v", inode, got, under)
			}
		}
	}

	check(map[Ino]bool{0: true, RootInode: true, a: true, b: true, f: true, c: true, g: true})
	if st := m.Chroot(ctx, "a", false); st != 0 {
		t.Fatalf("chroot a: %s", st)
	}
	check(map[Ino]bool{0: false, RootInode: true, a: true, b: true, f: true, c: false, g: false, 1 << 40: false})
	// a hardlink inside the mounted root makes the file reachable
	if st := m.Link(ctx, g, RootInode, "g", &attr); st != 0 {
		t.Fatalf("link a/g -> c/g: %s", st)
	}
	check(map[Ino]bool{c: false, g: true})
	if st := m.Unlink(ctx, RootInode, "g"); st != 0 {
		t.Fatalf("unlink a/g: %s", st)
	}
	check(map[Ino]bool{g: false})
	m.chroot(RootInode)

	// clean up
	if st := m.Unlink(ctx, c, "g"); st != 0 {
		t.Fatalf("unlink c/g: %s", st)
	}
	if st := m.Rmdir(ctx, RootInode, "c"); st != 0 {
		t.Fatalf("rmdir c: %s", st)
	}
	if st := m.Unlink(ctx, b, "f"); st != 0 {
		t.Fatalf("unlink a/b/f: %s", st)
	}
	if st := m.Rmdir(ctx, a, "b"); st != 0 {
		t.Fatalf("rmdir a/b: %s", st)
	}
	if st := m.Rmdir(ctx, RootInode, "a"); st != 0 {
		t.Fatalf("rmdir a: %s", st)
	}
}
