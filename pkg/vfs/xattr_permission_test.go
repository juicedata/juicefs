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
	"syscall"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta"
)

func TestVFSUserXattrPermissions(t *testing.T) {
	v, _ := createTestVFS(nil, "")
	root := NewLogContext(meta.Background())
	owner := NewLogContext(meta.NewContext(1000, 1000, []uint32{1000}))
	group := NewLogContext(meta.NewContext(2000, 2000, []uint32{2000, 1000}))
	other := NewLogContext(meta.NewContext(3000, 3000, []uint32{3000}))
	entry, fh, err := v.Create(owner, 1, "xattr-file", 0640, 0, syscall.O_RDWR)
	if err != 0 {
		t.Fatalf("create file: %s", err)
	}
	defer v.Release(owner, entry.Inode, fh)
	if err = v.SetXattr(root, entry.Inode, "user.test", []byte("value"), 0); err != 0 {
		t.Fatalf("set xattr as root: %s", err)
	}

	if value, err := v.GetXattr(group, entry.Inode, "user.test", 0); err != 0 || string(value) != "value" {
		t.Fatalf("group read xattr = %q, %s; want value", value, err)
	}
	if err := v.SetXattr(group, entry.Inode, "user.test", []byte("group"), 0); err != syscall.EACCES {
		t.Fatalf("group set xattr = %s, want EACCES", err)
	}
	if err := v.RemoveXattr(group, entry.Inode, "user.test"); err != syscall.EACCES {
		t.Fatalf("group remove xattr = %s, want EACCES", err)
	}

	if _, err := v.GetXattr(other, entry.Inode, "user.test", 0); err != syscall.EACCES {
		t.Fatalf("other read xattr = %s, want EACCES", err)
	}
	if err := v.SetXattr(other, entry.Inode, "user.test", []byte("other"), 0); err != syscall.EACCES {
		t.Fatalf("other set xattr = %s, want EACCES", err)
	}
	if err := v.RemoveXattr(other, entry.Inode, "user.test"); err != syscall.EACCES {
		t.Fatalf("other remove xattr = %s, want EACCES", err)
	}
	if value, err := v.GetXattr(owner, entry.Inode, "user.test", 0); err != 0 || string(value) != "value" {
		t.Fatalf("value changed by denied request: %q, %s", value, err)
	}

	if err := v.SetXattr(owner, entry.Inode, "user.test", []byte("updated"), 0); err != 0 {
		t.Fatalf("owner set xattr: %s", err)
	}
	if err := v.RemoveXattr(owner, entry.Inode, "user.test"); err != 0 {
		t.Fatalf("owner remove xattr: %s", err)
	}
	if _, err := v.GetXattr(owner, entry.Inode, "user.test", 0); err != meta.ENOATTR {
		t.Fatalf("get removed xattr = %s, want ENOATTR", err)
	}
}
