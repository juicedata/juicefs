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

package fuse

import (
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/vfs"
)

func testInHeader(pid, uid, gid uint32) *fuse.InHeader {
	return &fuse.InHeader{
		Caller: fuse.Caller{
			Owner: fuse.Owner{Uid: uid, Gid: gid},
			Pid:   pid,
		},
	}
}

func TestSquashContextGids(t *testing.T) {
	const (
		rootPid      uint32 = 999991
		userPid      uint32 = 999992
		nonSquashPid uint32 = 999993
	)
	expire := time.Now().Add(time.Minute)
	gidcache.Lock()
	gidcache.groups[rootPid] = &cItem{gids: []uint32{65534, 0, 10}, expire: expire}
	gidcache.groups[userPid] = &cItem{gids: []uint32{65534, 1000, 20}, expire: expire}
	gidcache.groups[nonSquashPid] = &cItem{gids: []uint32{1000, 10, 20}, expire: expire}
	gidcache.Unlock()
	t.Cleanup(func() {
		gidcache.Lock()
		delete(gidcache.groups, rootPid)
		delete(gidcache.groups, userPid)
		delete(gidcache.groups, nonSquashPid)
		gidcache.Unlock()
	})

	t.Run("root-squash", func(t *testing.T) {
		fs := newFileSystem(&vfs.Config{
			RootSquash: &vfs.AnonymousAccount{Uid: 65534, Gid: 65534},
		}, nil)

		ctx := fs.newContext(nil, testInHeader(rootPid, 0, 0))
		if ctx.Uid() != 65534 || ctx.Gid() != 65534 || !ctx.CheckPermission() {
			t.Fatalf("unexpected squashed root context: uid=%d gid=%d checkPerm=%v", ctx.Uid(), ctx.Gid(), ctx.CheckPermission())
		}
		if got := ctx.Gids(); !reflect.DeepEqual(got, []uint32{65534}) {
			t.Fatalf("squashed root Gids() = %v, want [65534]", got)
		}
		if got := ctx.WithValue("k", "v").Gids(); !reflect.DeepEqual(got, []uint32{65534}) {
			t.Fatalf("WithValue Gids() = %v, want [65534]", got)
		}
		releaseContext(ctx)

		// Verify non-root user is unaffected in default permission mode.
		userCtx := fs.newContext(nil, testInHeader(nonSquashPid, 1000, 1000))
		if userCtx.Uid() != 1000 || userCtx.Gid() != 1000 || userCtx.CheckPermission() {
			t.Fatalf("unexpected non-root context: uid=%d gid=%d checkPerm=%v", userCtx.Uid(), userCtx.Gid(), userCtx.CheckPermission())
		}
		if got := userCtx.Gids(); !reflect.DeepEqual(got, []uint32{1000}) {
			t.Fatalf("non-root default Gids() = %v, want [1000]", got)
		}
		releaseContext(userCtx)

		// Verify contextPool reuse resets squashed flag when NonDefaultPermission is enabled.
		fsNonDefault := newFileSystem(&vfs.Config{
			NonDefaultPermission: true,
			RootSquash:           &vfs.AnonymousAccount{Uid: 65534, Gid: 65534},
		}, nil)
		sqCtx := fsNonDefault.newContext(nil, testInHeader(rootPid, 0, 0))
		releaseContext(sqCtx)

		reusedCtx := fsNonDefault.newContext(nil, testInHeader(nonSquashPid, 1000, 1000))
		defer releaseContext(reusedCtx)
		if !reusedCtx.CheckPermission() {
			t.Fatalf("expected CheckPermission() = true for non-default-permission")
		}
		if got := reusedCtx.Gids(); !reflect.DeepEqual(got, []uint32{1000, 10, 20}) {
			t.Fatalf("reused non-squashed Gids() = %v, want [1000 10 20]", got)
		}
	})

	t.Run("all-squash", func(t *testing.T) {
		fs := newFileSystem(&vfs.Config{
			NonDefaultPermission: true,
			AllSquash:            &vfs.AnonymousAccount{Uid: 65534, Gid: 65534},
		}, nil)

		for _, h := range []*fuse.InHeader{
			testInHeader(rootPid, 0, 0),
			testInHeader(userPid, 1000, 1000),
		} {
			ctx := fs.newContext(nil, h)
			if ctx.Uid() != 65534 || ctx.Gid() != 65534 || !ctx.CheckPermission() {
				t.Fatalf("unexpected all-squash context: uid=%d gid=%d checkPerm=%v", ctx.Uid(), ctx.Gid(), ctx.CheckPermission())
			}
			if got := ctx.Gids(); !reflect.DeepEqual(got, []uint32{65534}) {
				t.Fatalf("all-squash Gids() for pid %d = %v, want [65534]", h.Pid, got)
			}
			releaseContext(ctx)
		}
	})

	t.Run("meta-permission", func(t *testing.T) {
		m := meta.NewClient("memkv://", nil)
		defer func() { _ = m.Shutdown() }()
		if err := m.Init(&meta.Format{
			Name:      "squash-test",
			UUID:      uuid.New().String(),
			Storage:   "mem",
			BlockSize: 4096,
		}, true); err != nil {
			t.Fatalf("init meta: %v", err)
		}

		rootCtx := meta.Background()
		var fileIno, dirIno, childIno meta.Ino
		if st := m.Mknod(rootCtx, meta.RootInode, "secret", meta.TypeFile, 0660, 0, 0, "", &fileIno, &meta.Attr{}); st != 0 {
			t.Fatalf("mknod secret: %v", st)
		}
		if st := m.Mkdir(rootCtx, meta.RootInode, "secret_dir", 0770, 0, 0, &dirIno, &meta.Attr{}); st != 0 {
			t.Fatalf("mkdir secret_dir: %v", st)
		}

		for name, conf := range map[string]*vfs.Config{
			"root-squash": {
				RootSquash: &vfs.AnonymousAccount{Uid: 65534, Gid: 65534},
			},
			"all-squash": {
				NonDefaultPermission: true,
				AllSquash:            &vfs.AnonymousAccount{Uid: 65534, Gid: 65534},
			},
		} {
			fs := newFileSystem(conf, nil)
			ctx := fs.newContext(nil, testInHeader(rootPid, 0, 0))
			if st := m.Open(ctx, fileIno, syscall.O_RDONLY, &meta.Attr{}); st != syscall.EACCES {
				t.Fatalf("%s: Open(O_RDONLY) on 0660 root:root = %v, want EACCES", name, st)
			}
			if st := m.Open(ctx, fileIno, syscall.O_RDWR, &meta.Attr{}); st != syscall.EACCES {
				t.Fatalf("%s: Open(O_RDWR) on 0660 root:root = %v, want EACCES", name, st)
			}
			if st := m.Lookup(ctx, dirIno, "missing", &childIno, &meta.Attr{}, true); st != syscall.EACCES {
				t.Fatalf("%s: Lookup in 0770 root:root = %v, want EACCES", name, st)
			}
			if st := m.Mknod(ctx, dirIno, "evil", meta.TypeFile, 0644, 0, 0, "", &childIno, &meta.Attr{}); st != syscall.EACCES {
				t.Fatalf("%s: Mknod in 0770 root:root = %v, want EACCES", name, st)
			}
			releaseContext(ctx)
		}
	})
}
