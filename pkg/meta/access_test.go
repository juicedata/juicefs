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

//mutate:disable
package meta

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"testing"
	"time"

	aclAPI "github.com/juicedata/juicefs/pkg/acl"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func testAccess(t *testing.T, m Meta) {
	require.NoError(t, m.Init(testFormat(), false))
	t.Run("ACLMask", func(t *testing.T) {
		cache := m.getBase().aclCache
		cache.Clear()
		defer cache.Clear()
		for i, tc := range []struct {
			name            string
			owner, uid, gid uint32
			mask            uint16
			want            syscall.Errno
		}{
			{"masked named user", 0, 1, 2, 2, syscall.EACCES},
			{"allowed named user", 0, 1, 3, 7, 0},
			{"masked named group", 0, 2, 2, 2, syscall.EACCES},
			{"allowed named group", 0, 2, 2, 7, 0},
			{"owner takes precedence", 1, 1, 3, 7, syscall.EACCES},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rule := &aclAPI.Rule{
					Owner: 5, Group: 4, Mask: tc.mask, Other: 1,
					NamedUsers:  aclAPI.Entries{{Id: 1, Perm: 6}},
					NamedGroups: aclAPI.Entries{{Id: 2, Perm: 6}},
				}
				attr := &Attr{Uid: tc.owner, Mode: rule.GetMode(), AccessACL: uint32(i + 1), Full: true}
				cache.Put(attr.AccessACL, rule)
				ctx := NewContext(1, tc.uid, []uint32{tc.gid})
				assert.Equal(t, tc.want, m.Access(ctx, 2, MODE_MASK_R|MODE_MASK_W, attr))
			})
		}
	})
	t.Run("StickyBit", func(t *testing.T) { testStickyBit(t, m) })
	t.Run("ChownPermission", func(t *testing.T) { testChownPermission(t, m) })
	t.Run("ACL", func(t *testing.T) { testACL(t, m) })
}

func testStickyBit(t *testing.T, m Meta) {
	root := Background()
	owner := NewContext(1, 1, []uint32{1})
	other := NewContext(1, 2, []uint32{2})
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			mkdir := func(name string, mode uint16) Ino {
				t.Helper()
				var dir Ino
				require.Zero(t, m.Mkdir(root, RootInode, name, mode, 0, 0, &dir, nil))
				t.Cleanup(func() { assert.Zero(t, m.Remove(root, RootInode, name, true, 1, nil)) })
				return dir
			}
			sticky := mkdir("sticky", 01777)
			normal := mkdir("normal", 0777)

			create := func(ctx Context, parent Ino, name string) {
				t.Helper()
				if kind == "directory" {
					require.Zero(t, m.Mkdir(ctx, parent, name, 0777, 0, 0, new(Ino), nil))
				} else {
					var ino Ino
					require.Zero(t, m.Create(ctx, parent, name, 0777, 0, 0, &ino, nil))
					t.Cleanup(func() { assert.Zero(t, m.Close(ctx, ino)) })
				}
			}
			remove := func(ctx Context, name string) syscall.Errno {
				if kind == "directory" {
					return m.Rmdir(ctx, sticky, name)
				}
				return m.Unlink(ctx, sticky, name)
			}
			create(owner, sticky, "a")
			create(owner, normal, "a")
			require.Equal(t, syscall.EACCES, remove(other, "a"))
			require.Equal(t, syscall.EACCES, m.Rename(other, sticky, "a", sticky, "b", 0, nil, nil))
			require.Equal(t, syscall.EACCES, m.Rename(other, sticky, "a", normal, "b", 0, nil, nil))

			create(other, sticky, "b")
			require.Equal(t, syscall.EACCES, m.Rename(other, sticky, "b", sticky, "a", 0, nil, nil))
			require.Equal(t, syscall.EACCES, m.Rename(owner, sticky, "a", sticky, "b", 0, nil, nil))
			require.Equal(t, syscall.EACCES, m.Rename(owner, normal, "a", sticky, "b", 0, nil, nil))

			require.Zero(t, m.Rename(owner, sticky, "a", sticky, "c", 0, nil, nil))
			require.Zero(t, remove(owner, "c"))
		})
	}
}

func testChownPermission(t *testing.T, m Meta) {
	root := Background()
	owner := NewContext(1, 1000, []uint32{1000, 3000})
	other := NewContext(1, 2000, []uint32{2000})
	// Linux retains SGID for a group member on a non-group-executable file.
	withoutExec := uint16(0644)
	if runtime.GOOS == "linux" {
		withoutExec = 02644
	}
	for _, tc := range []struct {
		name     string
		caller   Context
		mode     uint16
		want     syscall.Errno
		wantMode uint16
	}{
		{"non-owner cannot clear set-ID bits", other, 06644, syscall.EPERM, 06644},
		{"owner without group execute", owner, 06644, 0, withoutExec},
		{"owner with group execute", owner, 02654, 0, 0654},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ino Ino
			require.Zero(t, m.Create(root, RootInode, "chownf", 0644, 0, syscall.O_EXCL, &ino, nil))
			t.Cleanup(func() {
				assert.Zero(t, m.Close(root, ino))
				assert.Zero(t, m.Unlink(root, RootInode, "chownf"))
			})
			attr := Attr{Uid: owner.Uid(), Gid: 3000, Mode: tc.mode}
			require.Zero(t, m.SetAttr(root, ino, SetAttrUID|SetAttrGID|SetAttrMode, 0, &attr))
			require.Equal(t, tc.want, m.SetAttr(tc.caller, ino, SetAttrUID, 0, &Attr{Uid: owner.Uid()}))
			require.Zero(t, m.GetAttr(root, ino, &attr))
			assert.Equal(t, tc.wantMode, attr.Mode&07777)
		})
	}
}

func testACL(t *testing.T, m Meta) {
	ctx := Background()
	base := m.getBase()
	format := testFormat()
	format.EnableACL = true
	require.NoError(t, m.Init(format, false))
	defer func() { assert.NoError(t, m.Init(testFormat(), false)) }()
	defer base.aclCache.Clear()

	newDir := func(t *testing.T, name string) Ino {
		t.Helper()
		var ino Ino
		require.Zero(t, m.Mkdir(ctx, RootInode, name, 0644, 0, 0, &ino, nil))
		t.Cleanup(func() { assert.Zero(t, m.Rmdir(ctx, RootInode, name)) })
		return ino
	}
	checkRule := func(t *testing.T, ino Ino, kind uint8, want *aclAPI.Rule) {
		t.Helper()
		var got aclAPI.Rule
		require.Zero(t, m.GetFacl(ctx, ino, kind, &got))
		assert.True(t, got.IsEqual(want), "got %s, want %s", &got, want)
	}
	extended := &aclAPI.Rule{
		Owner: 7, Group: 7, Mask: 7, Other: 7,
		NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 4}},
	}

	t.Run("AccessMode", func(t *testing.T) {
		dir := newDir(t, "acl-mode")
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, extended.Dup()))
		checkRule(t, dir, aclAPI.TypeAccess, extended)
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, dir, &attr))
		assert.Equal(t, uint16(0777), attr.Mode)

		// chmod updates the mask, leaving the owning group's permissions intact.
		require.Zero(t, m.SetAttr(ctx, dir, SetAttrMode, 0, &Attr{Mode: 0555}))
		want := extended.Dup()
		want.Owner, want.Mask, want.Other = 5, 5, 5
		checkRule(t, dir, aclAPI.TypeAccess, want)

		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, &aclAPI.Rule{Owner: 5, Group: 7, Mask: 0xFFFF, Other: 5}))
		assert.Equal(t, ENOATTR, m.GetFacl(ctx, dir, aclAPI.TypeAccess, nil))
		require.Zero(t, m.GetAttr(ctx, dir, &attr))
		assert.Equal(t, uint16(0575), attr.Mode)
	})

	const mode = uint16(0222)
	inherit := func(t *testing.T, rule *aclAPI.Rule) (Ino, Ino, Attr) {
		t.Helper()
		parent := newDir(t, "acl-parent")
		require.Zero(t, m.SetFacl(ctx, parent, aclAPI.TypeDefault, rule.Dup()))
		var child Ino
		var attr Attr
		require.Zero(t, m.Mkdir(ctx, parent, "child", mode, 0022, 0, &child, &attr))
		t.Cleanup(func() { assert.Zero(t, m.Rmdir(ctx, parent, "child")) })
		return parent, child, attr
	}
	// The child's requested mode limits the access ACL, while the default ACL
	// is inherited unchanged. A minimal default ACL only sets permission bits.
	childAccess := extended.Dup()
	childAccess.Owner, childAccess.Mask, childAccess.Other = 2, 2, 2
	for _, tc := range []struct {
		name       string
		rule       *aclAPI.Rule
		wantMode   uint16
		wantAccess *aclAPI.Rule
	}{
		{"Extended", extended, mode, childAccess},
		{"Minimal", &aclAPI.Rule{Owner: 5, Group: 5, Mask: 0xFFFF, Other: 5}, 0, nil},
	} {
		t.Run("DefaultACL/"+tc.name, func(t *testing.T) {
			parent, child, attr := inherit(t, tc.rule)
			checkRule(t, parent, aclAPI.TypeDefault, tc.rule)
			checkRule(t, child, aclAPI.TypeDefault, tc.rule)
			assert.Equal(t, tc.wantMode, attr.Mode)
			if tc.wantAccess == nil {
				assert.Equal(t, ENOATTR, m.GetFacl(ctx, child, aclAPI.TypeAccess, &aclAPI.Rule{}))
			} else {
				base.aclCache.Clear()
				checkRule(t, child, aclAPI.TypeAccess, tc.wantAccess)
			}
		})
	}

	t.Run("ACLCacheHitWithGaps", func(t *testing.T) {
		parent, child, _ := inherit(t, extended)
		// Load only the child's ACL to leave gaps below its ID.
		base.aclCache.Clear()
		var inherited aclAPI.Rule
		require.Zero(t, m.GetFacl(ctx, child, aclAPI.TypeAccess, &inherited))
		cache := &aclCacheWithMissCount{Cache: base.aclCache}
		base.aclCache = cache
		defer func() { base.aclCache = cache.Cache }()
		require.NotEmpty(t, cache.Cache.GetMissIds())
		aclID := cache.GetId(&inherited)
		require.NotEqual(t, uint32(aclAPI.None), aclID)

		for i := 0; i < 2; i++ {
			require.Zero(t, m.SetFacl(ctx, child, aclAPI.TypeAccess, inherited.Dup()))
			var attr Attr
			require.Zero(t, m.GetAttr(ctx, child, &attr))
			assert.Equal(t, aclID, attr.AccessACL)
			assert.Zero(t, cache.missCalls, "cached setfacl should not load missing ACLs")

			name := fmt.Sprintf("acl-cache-%d", i)
			var inode Ino
			require.Zero(t, m.Mknod(ctx, parent, name, TypeFile, mode, 0022, 0, "", &inode, &attr))
			t.Cleanup(func() { assert.Zero(t, m.Unlink(ctx, parent, name)) })
			assert.Equal(t, aclID, attr.AccessACL)
			assert.Equal(t, mode, attr.Mode)
			assert.Zero(t, cache.missCalls, "cached inherited ACL should not load missing ACLs")
		}

		uncached := inherited.Dup()
		uncached.NamedUsers = aclAPI.Entries{{Id: 1002, Perm: 4}}
		require.Equal(t, uint32(aclAPI.None), cache.GetId(uncached))
		require.Zero(t, m.SetFacl(ctx, child, aclAPI.TypeAccess, uncached))
		assert.Positive(t, cache.missCalls, "uncached ACL should still load missing ACLs")
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, child, &attr))
		assert.NotEqual(t, aclID, attr.AccessACL)
		assert.Equal(t, mode, attr.Mode)
		cache.Clear()
		checkRule(t, child, aclAPI.TypeAccess, uncached)
	})

	t.Run("CachedACLSkipsTxn", func(t *testing.T) {
		_, child, attr := inherit(t, extended)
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
		require.Zero(t, base.en.doGetFacl(cctx, child, aclAPI.TypeAccess, attr.AccessACL, &got))
		assert.True(t, got.IsEqual(cached))
	})

	t.Run("resolve", func(t *testing.T) {
		owner := NewContext(0, 100, []uint32{100})
		var dir, file Ino
		require.Zero(t, m.Mkdir(owner, RootInode, "acl_resolve", 0755, 0, 0, &dir, &Attr{}))
		t.Cleanup(func() { assert.Zero(t, m.Rmdir(owner, RootInode, "acl_resolve")) })
		require.Zero(t, m.SetAttr(ctx, dir, SetAttrGID, 0, &Attr{Gid: 100}))
		require.Zero(t, m.Create(owner, dir, "f", 0644, 0, 0, &file, &Attr{}))
		t.Cleanup(func() {
			assert.Zero(t, m.Close(owner, file))
			assert.Zero(t, m.Unlink(owner, dir, "f"))
		})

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

	t.Run("LookupReusedAttr", func(t *testing.T) {
		dir := newDir(t, "acl-lookup")
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, &aclAPI.Rule{
			Owner: 7, Group: 5, Mask: 7, Other: 5,
			NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 3}},
		}))
		var file Ino
		require.Zero(t, m.Create(ctx, dir, "f", 0644, 0, 0, &file, nil))
		t.Cleanup(func() {
			assert.Zero(t, m.Close(ctx, file))
			assert.Zero(t, m.Unlink(ctx, dir, "f"))
		})

		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeDefault, &aclAPI.Rule{
			Owner: 7, Group: 5, Mask: 7, Other: 5,
			NamedUsers: aclAPI.Entries{{Id: 1001, Perm: 3}},
		}))

		// Path resolution reuses the parent's attr buffer for the child.
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, dir, &attr))
		require.NotEqual(t, uint32(aclAPI.None), attr.AccessACL)
		require.NotEqual(t, uint32(aclAPI.None), attr.DefaultACL)
		var inode Ino
		require.Zero(t, m.Lookup(ctx, dir, "f", &inode, &attr, false))
		assert.Equal(t, uint32(aclAPI.None), attr.AccessACL)
		assert.Equal(t, uint32(aclAPI.None), attr.DefaultACL)
		assert.Zero(t, m.Access(NewContext(0, 1001, []uint32{1001}), file, MODE_MASK_R, &attr))
	})

	t.Run("chmod", func(t *testing.T) { testACLChmod(t, m) })

	t.Run("CacheAll", func(t *testing.T) {
		dir := newDir(t, "acl-cache-all")
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, extended.Dup()))
		base.aclCache.Clear()
		require.NoError(t, base.en.cacheACLs(ctx))
		require.NotEqual(t, uint32(aclAPI.None), base.aclCache.GetId(extended))
		size := base.aclCache.Size()
		require.NoError(t, base.en.cacheACLs(ctx))
		assert.Equal(t, size, base.aclCache.Size())
	})
}

func testACLChmod(t *testing.T, m Meta) {
	ctx := Background()
	squashed := NewContext(0, 65534, []uint32{65534})
	grantee := NewContext(0, 1001, []uint32{1001})
	named := aclAPI.Entries{{Id: grantee.Uid(), Perm: 7}}
	fileRule := &aclAPI.Rule{Owner: 6, Mask: 7, NamedUsers: named}
	file := func(t *testing.T, parent Ino, name string, mode uint16) Ino {
		t.Helper()
		var ino Ino
		require.Zero(t, m.Mknod(ctx, parent, name, TypeFile, mode, 0, 0, "", &ino, nil))
		t.Cleanup(func() { assert.Zero(t, m.Unlink(ctx, parent, name)) })
		return ino
	}
	getAttr := func(t *testing.T, ino Ino) Attr {
		t.Helper()
		var attr Attr
		require.Zero(t, m.GetAttr(ctx, ino, &attr))
		return attr
	}

	t.Run("NonOwner", func(t *testing.T) {
		var dir Ino
		require.Zero(t, m.Mkdir(ctx, RootInode, "acl_chmod", 02755, 0, 0, &dir, nil))
		t.Cleanup(func() { assert.Zero(t, m.Rmdir(ctx, RootInode, "acl_chmod")) })
		defRule := &aclAPI.Rule{Owner: 7, Group: 5, Mask: 7, NamedUsers: named}
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeDefault, defRule))
		require.Zero(t, m.SetFacl(ctx, dir, aclAPI.TypeAccess, defRule.Dup()))
		require.Zero(t, m.SetAttr(ctx, dir, SetAttrMode, 0, &Attr{Mode: 02770}))

		aclFile := file(t, RootInode, "acl_chmod_file", 0600)
		require.Zero(t, m.SetFacl(ctx, aclFile, aclAPI.TypeAccess, fileRule.Dup()))
		inherited := file(t, dir, "inherit", 0640)
		plain := file(t, RootInode, "acl_chmod_plain", 0600)
		for _, ino := range []Ino{aclFile, inherited, plain, dir} {
			before := getAttr(t, ino)
			modes := []uint16{0777, 04777, before.Mode ^ 0007, before.Mode | 04000, before.Mode | 02000}
			if ino == dir {
				// Even repeating the mode or clearing SGID requires ownership on directories.
				modes = []uint16{0777, 04777, before.Mode, before.Mode & 01777}
			}
			for _, caller := range []Context{squashed, grantee} {
				for _, mode := range modes {
					assert.Equal(t, syscall.EPERM, m.CheckSetAttr(caller, ino, SetAttrMode, Attr{Mode: mode}), "check inode %d uid %d mode %o", ino, caller.Uid(), mode)
					assert.Equal(t, syscall.EPERM, m.SetAttr(caller, ino, SetAttrMode, 0, &Attr{Mode: mode}), "set inode %d uid %d mode %o", ino, caller.Uid(), mode)
				}
			}
			after := getAttr(t, ino)
			assert.Equal(t, before.Mode, after.Mode)
			assert.Equal(t, before.AccessACL, after.AccessACL)
		}
	})

	t.Run("KeepSGID", func(t *testing.T) {
		ino := file(t, RootInode, "acl_chmod_sgid", 02600)
		require.Zero(t, m.SetAttr(squashed, ino, SetAttrMode, 0, &Attr{Mode: 02600}))
		assert.Equal(t, uint16(02600), getAttr(t, ino).Mode)
	})

	for _, tc := range []struct {
		name string
		rule *aclAPI.Rule
		mode uint16
	}{
		{"Plain", nil, 0777},
		{"ACL", &aclAPI.Rule{Owner: 7, Group: 5, Mask: 7, Other: 5, NamedUsers: named}, 0775},
	} {
		t.Run("ClearSetID/"+tc.name, func(t *testing.T) {
			ino := file(t, RootInode, "acl_chmod_suid", 0755)
			if tc.rule != nil {
				require.Zero(t, m.SetFacl(ctx, ino, aclAPI.TypeAccess, tc.rule.Dup()))
			}
			require.Zero(t, m.SetAttr(ctx, ino, SetAttrMode, 0, &Attr{Mode: 06000 | tc.mode}))

			// Another client with a stale mode may repeat the kernel's SUID/SGID clear.
			for _, caller := range []Context{grantee, squashed} {
				require.Zero(t, m.CheckSetAttr(caller, ino, SetAttrMode, Attr{Mode: tc.mode}))
				require.Zero(t, m.SetAttr(caller, ino, SetAttrMode, 0, &Attr{Mode: tc.mode}))
				assert.Equal(t, tc.mode, getAttr(t, ino).Mode)
				if tc.rule != nil {
					var got aclAPI.Rule
					require.Zero(t, m.GetFacl(ctx, ino, aclAPI.TypeAccess, &got))
					assert.True(t, got.IsEqual(tc.rule))
				}
			}
		})
	}

	t.Run("Owner", func(t *testing.T) {
		ino := file(t, RootInode, "acl_chmod_owner", 0600)
		require.Zero(t, m.SetFacl(ctx, ino, aclAPI.TypeAccess, fileRule.Dup()))
		require.Zero(t, m.SetAttr(ctx, ino, SetAttrUID, 0, &Attr{Uid: grantee.Uid()}))
		// chmod by the owner updates the ACL mask and strips SGID outside the file's group.
		require.Zero(t, m.SetAttr(grantee, ino, SetAttrMode, 0, &Attr{Mode: 02750}))
		before := getAttr(t, ino)
		assert.Equal(t, uint16(0750), before.Mode)
		var got aclAPI.Rule
		require.Zero(t, m.GetFacl(ctx, ino, aclAPI.TypeAccess, &got))
		assert.Equal(t, uint16(7), got.Owner)
		assert.Equal(t, uint16(5), got.Mask)
		assert.Equal(t, uint16(0), got.Other)

		// Repeating the same mode as the owner still updates ctime.
		time.Sleep(time.Millisecond)
		require.Zero(t, m.SetAttr(grantee, ino, SetAttrMode, 0, &Attr{Mode: 0750}))
		after := getAttr(t, ino)
		assert.True(t, after.Ctime > before.Ctime ||
			(after.Ctime == before.Ctime && after.Ctimensec > before.Ctimensec))
	})
}
