//go:build !windows
// +build !windows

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

package vfs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

const (
	testIocSetFlags = 0x40086602
	testIocGetFlags = 0x80086601
	testSecrmFl     = 0x00000001
	testImmutableFl = 0x00000010
	testAppendFl    = 0x00000020
	testNodumpFl    = 0x00000040
)

func testSetFlags(v *VFS, ctx Context, ino Ino, iflag uint64) syscall.Errno {
	bufIn := make([]byte, 8)
	utils.NativeEndian.PutUint64(bufIn, iflag)
	return v.Ioctl(ctx, ino, testIocSetFlags, 0, bufIn, nil)
}

func testGetFlags(t *testing.T, v *VFS, ctx Context, ino Ino) uint64 {
	t.Helper()
	bufOut := make([]byte, 8)
	if e := v.Ioctl(ctx, ino, testIocGetFlags, 0, nil, bufOut); e != 0 {
		t.Fatalf("get flags: %s", e)
	}
	return utils.NativeEndian.Uint64(bufOut)
}

func testMetaFlags(t *testing.T, v *VFS, ino Ino) uint8 {
	t.Helper()
	var attr Attr
	if e := v.Meta.GetAttr(meta.Background(), ino, &attr); e != 0 {
		t.Fatalf("get attr: %s", e)
	}
	return attr.Flags
}

// FS_IOC_SETFLAGS carries the whole resulting flag mask rather than a delta, and
// on kernels older than 5.13 -- or whenever FS_IOC_SETFLAGS_32 is used -- it is
// handed to the filesystem without the kernel checking it at all. So the rules
// vfs_fileattr_set() applies have to be reproduced here:
//
//	immutable/append : only root may change them, in either direction
//	skip-trash       : the owner may change it, like the kernel does for FS_SECRM_FL
//	any flag         : the caller must own the file
//
// Flags that this ioctl does not map, such as the Windows attributes, must be
// left alone.
func TestIoctlSetFlagsPermission(t *testing.T) {
	v, _ := createTestVFS(nil, "")
	rootCtx := NewLogContext(meta.NewContext(1, 0, []uint32{0}))
	userCtx := NewLogContext(meta.NewContext(10, 1, []uint32{2, 3}))
	otherCtx := NewLogContext(meta.NewContext(11, 4, []uint32{5}))

	// owned by the unprivileged user, so only the flag rules can protect it
	newFile := func(name string) Ino {
		t.Helper()
		fe, e := v.Mknod(rootCtx, 1, name, 0666|syscall.S_IFREG, 0, 0)
		if e != 0 {
			t.Fatalf("mknod %s: %s", name, e)
		}
		if _, e := v.SetAttr(rootCtx, fe.Inode, meta.SetAttrUID|meta.SetAttrGID, 0, 0, 1, 2, 0, 0, 0, 0, 0); e != 0 {
			t.Fatalf("chown %s: %s", name, e)
		}
		return fe.Inode
	}

	t.Run("privileged flags need root", func(t *testing.T) {
		for _, c := range []struct {
			name string
			flag uint64
		}{
			{"immutable", testImmutableFl},
			{"append", testAppendFl},
		} {
			ino := newFile(c.name)

			// a non-root user cannot raise a protected flag
			if e := testSetFlags(v, userCtx, ino, c.flag); e != syscall.EPERM {
				t.Fatalf("non-root setting %s should be EPERM, got %s", c.name, e)
			}
			if e := testSetFlags(v, rootCtx, ino, c.flag); e != 0 {
				t.Fatalf("root should be able to set %s: %s", c.name, e)
			}
			if flags := testGetFlags(t, v, rootCtx, ino); flags&c.flag == 0 {
				t.Fatalf("%s flag was not set: %x", c.name, flags)
			}

			// the regression: clearing sends a mask without the protected bit
			if e := testSetFlags(v, userCtx, ino, 0); e != syscall.EPERM {
				t.Fatalf("non-root clearing %s should be EPERM, got %s", c.name, e)
			}
			if flags := testGetFlags(t, v, rootCtx, ino); flags&c.flag == 0 {
				t.Fatalf("%s flag was cleared by a non-root user: %x", c.name, flags)
			}

			// a write that does not change any protected flag is not privileged,
			// matching fileattr_set_prepare()
			if e := testSetFlags(v, userCtx, ino, c.flag); e != 0 {
				t.Fatalf("non-root no-op write of %s should be allowed, got %s", c.name, e)
			}

			if e := testSetFlags(v, rootCtx, ino, 0); e != 0 {
				t.Fatalf("root should be able to clear %s: %s", c.name, e)
			}
			if flags := testGetFlags(t, v, rootCtx, ino); flags&c.flag != 0 {
				t.Fatalf("%s flag should be cleared: %x", c.name, flags)
			}
			if e := testSetFlags(v, userCtx, ino, 0); e != 0 {
				t.Fatalf("non-root no-op write on unflagged file should be allowed, got %s", e)
			}
		}
	})

	// the kernel only gates APPEND and IMMUTABLE on CAP_LINUX_IMMUTABLE, so an
	// owner is free to toggle skip-trash on their own files
	t.Run("skip-trash needs no privilege", func(t *testing.T) {
		ino := newFile("skip-trash")

		if e := testSetFlags(v, userCtx, ino, testSecrmFl); e != 0 {
			t.Fatalf("owner should be able to set skip-trash: %s", e)
		}
		if flags := testGetFlags(t, v, userCtx, ino); flags&testSecrmFl == 0 {
			t.Fatalf("skip-trash flag was not set: %x", flags)
		}
		if e := testSetFlags(v, userCtx, ino, 0); e != 0 {
			t.Fatalf("owner should be able to clear skip-trash: %s", e)
		}
		if flags := testGetFlags(t, v, userCtx, ino); flags&testSecrmFl != 0 {
			t.Fatalf("skip-trash flag should be cleared: %x", flags)
		}
	})

	// inode_owner_or_capable(): a non-owner may not touch the flags at all, not
	// even the ones that need no privilege, and not even when nothing changes
	t.Run("non-owner is rejected", func(t *testing.T) {
		ino := newFile("non-owner")

		if e := testSetFlags(v, otherCtx, ino, 0); e != syscall.EPERM {
			t.Fatalf("non-owner no-op write should be EPERM, got %s", e)
		}
		if e := testSetFlags(v, otherCtx, ino, testSecrmFl); e != syscall.EPERM {
			t.Fatalf("non-owner setting skip-trash should be EPERM, got %s", e)
		}
		if e := testSetFlags(v, otherCtx, ino, testImmutableFl); e != syscall.EPERM {
			t.Fatalf("non-owner setting immutable should be EPERM, got %s", e)
		}
		if flags := testGetFlags(t, v, rootCtx, ino); flags != 0 {
			t.Fatalf("flags should be untouched: %x", flags)
		}
	})

	// FS_IOC_SETFLAGS does not carry the Windows attributes, so a client that
	// cannot see them must not drop them
	t.Run("keeps unmapped flags", func(t *testing.T) {
		ino := newFile("unmapped")
		hidden := &Attr{Flags: meta.FlagWindowsHidden | meta.FlagWindowsArchive}
		if e := v.Meta.SetAttr(rootCtx, ino, meta.SetAttrFlag, 0, hidden); e != 0 {
			t.Fatalf("set windows attributes: %s", e)
		}

		if e := testSetFlags(v, rootCtx, ino, testImmutableFl); e != 0 {
			t.Fatalf("root should be able to set immutable: %s", e)
		}
		if flags := testMetaFlags(t, v, ino); flags != meta.FlagWindowsHidden|meta.FlagWindowsArchive|meta.FlagImmutable {
			t.Fatalf("windows attributes were dropped: %x", flags)
		}

		if e := testSetFlags(v, rootCtx, ino, 0); e != 0 {
			t.Fatalf("root should be able to clear immutable: %s", e)
		}
		if flags := testMetaFlags(t, v, ino); flags != meta.FlagWindowsHidden|meta.FlagWindowsArchive {
			t.Fatalf("windows attributes were dropped: %x", flags)
		}
	})

	t.Run("unsupported flags are rejected", func(t *testing.T) {
		ino := newFile("unsupported")
		if e := testSetFlags(v, rootCtx, ino, testNodumpFl); e != syscall.ENOTSUP {
			t.Fatalf("unsupported flag should be ENOTSUP, got %s", e)
		}
	})
}

func TestIoctlSetFlagsRejectsStaleCachedPermissions(t *testing.T) {
	metaURL := "sqlite3://" + filepath.Join(t.TempDir(), "meta.db")
	v, _ := createTestVFS(func(conf *meta.Config) {
		conf.OpenCache = time.Minute
	}, metaURL)
	t.Cleanup(func() { _ = v.Meta.Shutdown() })

	rootCtx := NewLogContext(meta.NewContext(1, 0, []uint32{0}))
	userCtx := NewLogContext(meta.NewContext(10, 1, []uint32{2, 3}))

	writer := meta.NewClient(metaURL, meta.DefaultConf())
	if _, err := writer.Load(true); err != nil {
		t.Fatalf("load metadata for second client: %s", err)
	}
	t.Cleanup(func() { _ = writer.Shutdown() })

	for _, c := range []struct {
		name string
		flag uint8
	}{
		{"immutable", meta.FlagImmutable},
		{"append", meta.FlagAppend},
	} {
		t.Run(c.name, func(t *testing.T) {
			fe, e := v.Mknod(rootCtx, 1, c.name, 0666|syscall.S_IFREG, 0, 0)
			if e != 0 {
				t.Fatalf("mknod: %s", e)
			}
			if _, e = v.SetAttr(rootCtx, fe.Inode, meta.SetAttrUID|meta.SetAttrGID, 0, 0, 1, 2, 0, 0, 0, 0, 0); e != 0 {
				t.Fatalf("chown: %s", e)
			}

			// Keep the first client's pre-change flags cached while another
			// client sets a privileged flag in metadata.
			var cached Attr
			if e = v.Meta.Open(userCtx, fe.Inode, syscall.O_RDONLY, &cached); e != 0 {
				t.Fatalf("populate open cache: %s", e)
			}
			defer v.Meta.Close(userCtx, fe.Inode)

			if e = writer.SetAttr(rootCtx, fe.Inode, meta.SetAttrFlag, 0, &meta.Attr{Flags: c.flag}); e != 0 {
				t.Fatalf("second client setting %s: %s", c.name, e)
			}

			if e = testSetFlags(v, userCtx, fe.Inode, 0); e != syscall.EPERM {
				t.Errorf("owner clearing stale cached %s should be EPERM, got %s", c.name, e)
			}

			var current Attr
			if e = writer.GetAttr(rootCtx, fe.Inode, &current); e != 0 {
				t.Fatalf("get flags from second client: %s", e)
			}
			if current.Flags&c.flag == 0 {
				t.Errorf("%s was cleared using stale cached flags", c.name)
			}
		})
	}
}

// FS_IOC_SETFLAGS only replaces the flags it maps, and the merge with the rest
// must use the flags in metadata, not the stale ones in the open cache.
func TestIoctlSetFlagsKeepsUnmappedFlagsFromStaleCache(t *testing.T) {
	metaURL := "sqlite3://" + filepath.Join(t.TempDir(), "meta.db")
	v, _ := createTestVFS(func(conf *meta.Config) {
		conf.OpenCache = time.Minute
	}, metaURL)
	t.Cleanup(func() { _ = v.Meta.Shutdown() })

	rootCtx := NewLogContext(meta.NewContext(1, 0, []uint32{0}))

	writer := meta.NewClient(metaURL, meta.DefaultConf())
	if _, err := writer.Load(true); err != nil {
		t.Fatalf("load metadata for second client: %s", err)
	}
	t.Cleanup(func() { _ = writer.Shutdown() })

	fe, e := v.Mknod(rootCtx, 1, "unmapped", 0666|syscall.S_IFREG, 0, 0)
	if e != 0 {
		t.Fatalf("mknod: %s", e)
	}
	var cached Attr
	if e = v.Meta.Open(rootCtx, fe.Inode, syscall.O_RDONLY, &cached); e != 0 {
		t.Fatalf("populate open cache: %s", e)
	}
	defer v.Meta.Close(rootCtx, fe.Inode)

	windows := meta.FlagWindowsHidden | meta.FlagWindowsArchive
	if e = writer.SetAttr(rootCtx, fe.Inode, meta.SetAttrWindowsFlags, 0, &meta.Attr{Flags: uint8(windows)}); e != 0 {
		t.Fatalf("second client setting windows attributes: %s", e)
	}

	if e = testSetFlags(v, rootCtx, fe.Inode, testImmutableFl); e != 0 {
		t.Fatalf("root setting immutable: %s", e)
	}
	var current Attr
	if e = writer.GetAttr(rootCtx, fe.Inode, &current); e != 0 {
		t.Fatalf("get flags from second client: %s", e)
	}
	if want := uint8(windows | meta.FlagImmutable); current.Flags != want {
		t.Fatalf("flags = %x, want %x", current.Flags, want)
	}
	// the local cache is refreshed with the merged flags
	if flags := testGetFlags(t, v, rootCtx, fe.Inode); flags != testImmutableFl {
		t.Fatalf("cached flags = %x, want %x", flags, testImmutableFl)
	}
	if flags := testMetaFlags(t, v, fe.Inode); flags != current.Flags {
		t.Fatalf("cached flags = %x, want %x", flags, current.Flags)
	}
}

func TestHandleStateSecurity(t *testing.T) {
	t.Run("dump mode 0600 symlink safety and delete without bak", func(t *testing.T) {
		v, _ := createTestVFS(nil, "")
		t.Cleanup(func() { require.NoError(t, v.Meta.Shutdown()) })

		ctx := NewLogContext(meta.Background())
		entry, fh, st := v.Create(ctx, 1, "state-file", 0o600, 0, syscall.O_RDWR)
		require.Zero(t, st)
		t.Cleanup(func() {
			_ = v.Meta.Close(ctx, entry.Inode)
			v.ReleaseHandler(entry.Inode, fh)
		})

		dir := t.TempDir()
		victim := filepath.Join(dir, "victim")
		require.NoError(t, os.WriteFile(victim, []byte("untouched"), 0o600))
		statePath := filepath.Join(dir, "state.json")
		require.NoError(t, os.Symlink(victim, statePath))

		// Even under umask 0, dumpAllHandles writes 0600 atomically without following symlinks.
		oldUmask := syscall.Umask(0)
		err := v.dumpAllHandles(statePath)
		syscall.Umask(oldUmask)
		require.NoError(t, err)

		victimData, err := os.ReadFile(victim)
		require.NoError(t, err)
		require.Equal(t, "untouched", string(victimData))

		fi, err := os.Lstat(statePath)
		require.NoError(t, err)
		require.True(t, fi.Mode().IsRegular())
		require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

		// Reloading restores handles, removes state.json, and leaves no .bak file.
		v2, _ := createTestVFS(nil, "")
		t.Cleanup(func() { require.NoError(t, v2.Meta.Shutdown()) })
		require.NoError(t, v2.loadAllHandles(statePath))
		require.Equal(t, entry.Inode, v2.handleIno[fh])
		v2.ReleaseHandler(entry.Inode, fh)

		_, err = os.Lstat(statePath)
		require.True(t, os.IsNotExist(err), "state file must be removed after load")
		_, err = os.Lstat(statePath + ".bak")
		require.True(t, os.IsNotExist(err), "state .bak file must not be created")
	})

	t.Run("reject untrusted mode symlink and foreign uid", func(t *testing.T) {
		dir := t.TempDir()
		payload := []byte(`{"Handler":{"2":{"Inode":10,"Length":16,"Flags":2}},"NextFh":4}`)

		for _, tc := range []struct {
			name string
			mode os.FileMode
		}{
			{"world-writable", 0o666},
			{"group-writable", 0o620},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := filepath.Join(dir, tc.name+".json")
				oldUmask := syscall.Umask(0)
				err := os.WriteFile(p, payload, tc.mode)
				syscall.Umask(oldUmask)
				require.NoError(t, err)

				v, _ := createTestVFS(nil, "")
				t.Cleanup(func() { require.NoError(t, v.Meta.Shutdown()) })
				require.Error(t, v.loadAllHandles(p))
				require.Empty(t, v.handleIno)
				// Rejected file should not be silently unlinked.
				_, err = os.Lstat(p)
				require.NoError(t, err)
			})
		}

		// Symlink must be rejected via O_NOFOLLOW without removing it.
		target := filepath.Join(dir, "real.json")
		require.NoError(t, os.WriteFile(target, payload, 0o600))
		link := filepath.Join(dir, "link.json")
		require.NoError(t, os.Symlink(target, link))

		v, _ := createTestVFS(nil, "")
		t.Cleanup(func() { require.NoError(t, v.Meta.Shutdown()) })
		require.Error(t, v.loadAllHandles(link))
		require.Empty(t, v.handleIno)
		_, err := os.Lstat(link)
		require.NoError(t, err)

		// Foreign UID must be rejected without removing the file.
		require.Error(t, v.loadAllHandlesForUID(target, currentEUID()+1))
		require.Empty(t, v.handleIno)
		_, err = os.Lstat(target)
		require.NoError(t, err)
	})

	t.Run("skip invalid and writable special handles", func(t *testing.T) {
		dir := t.TempDir()
		statePath := filepath.Join(dir, "invalid.json")
		raw, err := json.Marshal(state{
			Handler: map[uint64]saveHandle{
				0:  {Inode: 10, Flags: syscall.O_RDONLY},
				2:  {Inode: 0, Flags: syscall.O_RDWR},
				4:  {Inode: uint64(controlInode), Flags: syscall.O_RDWR},
				6:  {Inode: uint64(StatsInode), Flags: syscall.O_RDWR},
				8:  {Inode: uint64(minInternalNode + 999), Flags: syscall.O_RDONLY},
				10: {Inode: uint64(StatsInode), Flags: syscall.O_RDONLY, Data: "6f6b"},
				12: {Inode: 42, Length: 64, Flags: syscall.O_RDWR},
			},
			NextFh: 14,
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(statePath, raw, 0o600))

		v, _ := createTestVFS(nil, "")
		t.Cleanup(func() { require.NoError(t, v.Meta.Shutdown()) })
		require.NoError(t, v.loadAllHandles(statePath))

		require.Len(t, v.handleIno, 2)
		require.Equal(t, Ino(StatsInode), v.handleIno[10])
		require.Equal(t, Ino(42), v.handleIno[12])
		require.NotContains(t, v.handleIno, uint64(0))
		require.NotContains(t, v.handleIno, uint64(2))
		require.NotContains(t, v.handleIno, uint64(4))
		require.NotContains(t, v.handleIno, uint64(6))
		require.NotContains(t, v.handleIno, uint64(8))

		statsH := v.findHandle(StatsInode, 10)
		require.NotNil(t, statsH)
		require.Nil(t, statsH.reader)
		require.Nil(t, statsH.writer)
		require.Equal(t, []byte("ok"), statsH.data)

		fileH := v.findHandle(42, 12)
		require.NotNil(t, fileH)
		require.NotNil(t, fileH.reader)
		require.NotNil(t, fileH.writer)
		v.ReleaseHandler(42, 12)
	})
}
