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

package object

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFileLookupPathAliases(t *testing.T) {
	store := &filestore{root: t.TempDir() + "/"}
	for _, key := range []string{"a", "dir/a"} {
		if err := store.Put(t.Context(), key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"./a", "dir//a", "dir//"} {
		for _, follow := range []bool{false, true} {
			if obj, err := store.Lookup(t.Context(), key, follow); obj != nil || !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Lookup(%q, follow=%t) = %v, %v; want absent", key, follow, obj, err)
			}
		}
	}
}

func TestFileLookupStorageRoot(t *testing.T) {
	dir := t.TempDir()
	for _, suffix := range []string{"//", "/./", "/name-"} {
		store, err := newDisk(dir+suffix, "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Put(t.Context(), "key", strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
		o, err := store.(KeyLookup).Lookup(t.Context(), "key", false)
		if err != nil || o.Key() != "key" || o.Size() != 4 {
			t.Errorf("root %q: lookup = %v, %v", suffix, o, err)
		}
		objs, _, _, err := store.List(t.Context(), "key", "", "", "/", 2, false)
		if err != nil || len(objs) != 1 || objs[0].Key() != "key" {
			t.Errorf("root %q: list = %v, %v", suffix, objs, err)
		}
	}
	if _, err := os.Stat(dir + "/name-key"); err != nil {
		t.Fatal(err)
	}
}

func TestFileListNativeRoot(t *testing.T) {
	dir := t.TempDir()
	name := "name-a"
	if os.PathSeparator != '\\' {
		name = `name-back\slash`
	}
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "name-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		root, prefix string
		want         []string
	}{
		{dir + "/", "name-", []string{name, "name-dir/"}},
		{filepath.Join(dir, "name-"), "", []string{strings.TrimPrefix(name, "name-"), "dir/"}},
	} {
		store := &filestore{root: tc.root}
		objs, _, _, err := store.List(t.Context(), tc.prefix, "", "", "/", 10, false)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, obj := range objs {
			keys = append(keys, obj.Key())
		}
		if !reflect.DeepEqual(keys, tc.want) {
			t.Errorf("List from %q = %q, want %q", tc.root, keys, tc.want)
		}
	}
}

func TestFileLookupSymlinkAncestor(t *testing.T) {
	store := &filestore{root: t.TempDir() + "/"}
	if err := store.Put(t.Context(), "dir/real/sub/file", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	if err := store.Symlink("real", "dir/alias"); err != nil {
		t.Fatal(err)
	}
	const key = "dir/alias/sub/file"
	if obj, err := store.Lookup(t.Context(), key, false); obj != nil || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no-follow lookup = %v, %v; want absent", obj, err)
	}
	if obj, err := store.Lookup(t.Context(), key, true); err != nil || obj.Key() != key || obj.Size() != 4 {
		t.Errorf("follow lookup = %v, %v", obj, err)
	}
	if obj, err := store.Lookup(t.Context(), "dir/alias", false); err != nil || !obj.IsSymlink() {
		t.Errorf("lookup of link itself = %v, %v", obj, err)
	}
}

func TestPrefixKeyLookup(t *testing.T) {
	base := &filestore{root: t.TempDir() + "/"}
	if err := base.Put(t.Context(), "one/two/file", strings.NewReader("data")); err != nil {
		t.Fatal(err)
	}
	store := WithPrefix(WithPrefix(base, "one/"), "two/")
	lookup, ok := As[KeyLookup](store)
	if !ok {
		t.Fatal("prefix hides KeyLookup")
	}
	o, err := lookup.Lookup(t.Context(), "file", false)
	if err != nil || o.Key() != "file" || o.Size() != 4 {
		t.Fatalf("prefixed lookup = %v, %v", o, err)
	}
	if err := base.Symlink("two", "one/link"); err != nil {
		t.Fatal(err)
	}
	lookup, ok = As[KeyLookup](WithPrefix(base, "one/link/"))
	if !ok {
		t.Fatal("prefix hides KeyLookup")
	}
	if o, err := lookup.Lookup(t.Context(), "file", false); o != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-follow lookup through prefix link = %v, %v", o, err)
	}
}

type inclusiveDelimiterStore struct{ ObjectStorage }

func (inclusiveDelimiterStore) List(_ context.Context, prefix, marker, token, delimiter string, limit int64, follow bool) ([]Object, bool, string, error) {
	if prefix == "" && token == "" {
		return []Object{&obj{key: "a"}, &obj{key: "b/", isDir: true}}, true, "next", nil
	}
	if token == "" {
		return []Object{&obj{key: "b/x"}}, true, "next", nil
	}
	if prefix == "" {
		return []Object{&obj{key: marker, isDir: true}, &obj{key: "c"}}, false, "", nil
	}
	return []Object{&obj{key: marker}, &obj{key: "b/y"}}, false, "", nil
}

func TestListAllWithDelimiterInclusivePages(t *testing.T) {
	ch, err := ListAllWithDelimiter(t.Context(), inclusiveDelimiterStore{}, "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for o := range ch {
		if o == nil {
			t.Fatal("listing failed")
		}
		keys = append(keys, o.Key())
	}
	if want := []string{"a", "b/", "b/x", "b/y", "c"}; !reflect.DeepEqual(keys, want) {
		t.Fatalf("keys = %q, want %q", keys, want)
	}
}
