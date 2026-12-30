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
	"testing"
)

func hasDirParent(base *baseMeta, ino Ino) bool {
	base.parentMu.Lock()
	defer base.parentMu.Unlock()
	_, ok := base.dirParents[ino]
	return ok
}

func dirParentOf(base *baseMeta, ino Ino) (Ino, bool) {
	base.parentMu.Lock()
	defer base.parentMu.Unlock()
	parent, ok := base.dirParents[ino]
	return parent, ok
}

// testDirParentsLazyCache runs against all metadata engines from testMeta.
func testDirParentsLazyCache(t *testing.T, m Meta) {
	t.Run("DirParentsLazyCache", func(t *testing.T) {
		base := m.getBase()
		ctx := Background()
		attr := &Attr{}
		mkdir := func(parent Ino, name string) Ino {
			t.Helper()
			var ino Ino
			if st := m.Mkdir(ctx, parent, name, 0755, 022, 0, &ino, attr); st != 0 {
				t.Fatalf("mkdir %s: %s", name, st)
			}
			return ino
		}
		stale := func(ino, parent Ino) {
			base.parentMu.Lock()
			base.dirParents[ino] = parent
			base.parentMu.Unlock()
		}

		d1 := mkdir(RootInode, "lazy-d1")
		d2 := mkdir(d1, "lazy-d2")
		d3 := mkdir(RootInode, "lazy-d3")
		d4 := mkdir(RootInode, "lazy-d4")
		d5 := mkdir(RootInode, "lazy-d5")

		// Mkdir populates the cache on the write path; start the read assertions cold.
		base.parentMu.Lock()
		for _, ino := range []Ino{d1, d2, d3, d4, d5} {
			delete(base.dirParents, ino)
		}
		base.parentMu.Unlock()

		// Read-only traversal must not populate the cache.
		var ino Ino
		if st := m.Lookup(ctx, RootInode, "lazy-d1", &ino, attr, false); st != 0 {
			t.Fatalf("lookup d1: %s", st)
		}
		if st := m.GetAttr(ctx, d1, attr); st != 0 {
			t.Fatalf("getattr d1: %s", st)
		}
		if hasDirParent(base, d1) {
			t.Fatalf("Lookup/GetAttr should not populate dirParents")
		}

		// The quota walk still finds the parent and caches it on miss.
		if p, st := base.getDirParent(ctx, d2); st != 0 || p != d1 {
			t.Fatalf("getDirParent(%d) = %d, %s; want %d", d2, p, st, d1)
		}
		if !hasDirParent(base, d2) {
			t.Fatalf("getDirParent should populate dirParents on cache miss")
		}

		// Simulate a directory moved by another client: the local cache keeps
		// the old parent. Lookup/GetAttr must repair the existing entry.
		stale(d2, d3)
		if st := m.GetAttr(ctx, d2, attr); st != 0 {
			t.Fatalf("getattr d2: %s", st)
		}
		if p, st := base.getDirParent(ctx, d2); st != 0 || p != d1 {
			t.Fatalf("GetAttr should refresh stale parent of %d: got %d, %s; want %d", d2, p, st, d1)
		}
		stale(d2, d3)
		if st := m.Lookup(ctx, d1, "lazy-d2", &ino, attr, false); st != 0 {
			t.Fatalf("lookup d2: %s", st)
		}
		if p, st := base.getDirParent(ctx, d2); st != 0 || p != d1 {
			t.Fatalf("Lookup should refresh stale parent of %d: got %d, %s; want %d", d2, p, st, d1)
		}

		// Rename is a write path and must keep the cached parent up to date.
		// Move d1 (with d2 inside) under a new parent d3.
		var moved Ino
		if st := m.Rename(ctx, RootInode, "lazy-d1", d3, "lazy-d1b", 0, &moved, attr); st != 0 {
			t.Fatalf("rename d1: %s", st)
		}
		if p, st := base.getDirParent(ctx, d1); st != 0 || p != d3 {
			t.Fatalf("getDirParent(%d) after move = %d, %s; want %d", d1, p, st, d3)
		}
		if p, st := base.getDirParent(ctx, d2); st != 0 || p != d1 {
			t.Fatalf("getDirParent(%d) after rename = %d, %s; want %d", d2, p, st, d1)
		}

		// Rename-overwrite must drop the stale entry of the replaced directory.
		if _, st := base.getDirParent(ctx, d5); st != 0 {
			t.Fatalf("getDirParent d5: %s", st)
		}
		if !hasDirParent(base, d5) {
			t.Fatalf("getDirParent should cache the parent of %d", d5)
		}
		var replaced Ino
		if st := m.Rename(ctx, RootInode, "lazy-d4", RootInode, "lazy-d5", 0, &replaced, attr); st != 0 {
			t.Fatalf("rename d4 over d5: %s", st)
		}
		if hasDirParent(base, d5) {
			t.Fatalf("rename-overwrite should drop dirParents entry of %d", d5)
		}

		// Rmdir is a write path and must drop the cached parent.
		d6 := mkdir(RootInode, "lazy-d6")
		if _, st := base.getDirParent(ctx, d6); st != 0 {
			t.Fatalf("getDirParent d6: %s", st)
		}
		if p, ok := dirParentOf(base, d6); !ok || p != RootInode {
			t.Fatalf("dirParents[%d] = %d, %v; want %d, true", d6, p, ok, RootInode)
		}
		if st := m.Rmdir(ctx, RootInode, "lazy-d6"); st != 0 {
			t.Fatalf("rmdir d6: %s", st)
		}
		if hasDirParent(base, d6) {
			t.Fatalf("rmdir should drop dirParents entry of %d", d6)
		}

		// RenameExchange must re-anchor both directories.
		e1 := mkdir(RootInode, "lazy-e1")
		e2 := mkdir(d3, "lazy-e2")
		for _, ino := range []Ino{e1, e2} {
			if _, st := base.getDirParent(ctx, ino); st != 0 {
				t.Fatalf("getDirParent %d: %s", ino, st)
			}
		}
		var exchanged Ino
		if st := m.Rename(ctx, RootInode, "lazy-e1", d3, "lazy-e2", RenameExchange, &exchanged, attr); st != 0 {
			t.Fatalf("rename exchange: %s", st)
		}
		if p, ok := dirParentOf(base, e1); !ok || p != d3 {
			t.Fatalf("dirParents[%d] after exchange = %d, %v; want %d, true", e1, p, ok, d3)
		}
		if p, ok := dirParentOf(base, e2); !ok || p != RootInode {
			t.Fatalf("dirParents[%d] after exchange = %d, %v; want %d, true", e2, p, ok, RootInode)
		}

		// Only directories belong in the cache.
		var file Ino
		if st := m.Create(ctx, RootInode, "lazy-file", 0644, 022, 0, &file, attr); st != 0 {
			t.Fatalf("create file: %s", st)
		}
		if _, st := base.getDirParent(ctx, file); st != 0 {
			t.Fatalf("getDirParent file: %s", st)
		}
		if hasDirParent(base, file) {
			t.Fatalf("getDirParent must not cache non-directory inode %d", file)
		}
	})
}
