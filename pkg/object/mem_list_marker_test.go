/*
 * JuiceFS, Copyright 2018 Juicedata, Inc.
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
	"bytes"
	"context"
	"fmt"
	"reflect"
	"testing"
)

func TestListGroupedPrefixMarker(t *testing.T) {
	ctx := context.Background()
	for _, backend := range []string{"mem", "file"} {
		t.Run(backend, func(t *testing.T) {
			var store ObjectStorage
			var err error
			switch backend {
			case "mem":
				store, err = newMem("grouped-marker", "", "", "")
			case "file":
				store, err = newDisk(t.TempDir()+"/", "", "", "")
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"p/a/x", "p/a/y", "p/b"} {
				if err := store.Put(ctx, key, bytes.NewReader([]byte("x"))); err != nil {
					t.Fatalf("put %q: %s", key, err)
				}
			}
			marker, token := "p/", ""
			for i, want := range []string{"p/a/", "p/b"} {
				objects, _, next, err := store.List(ctx, "p/", marker, token, "/", 1, true)
				if err != nil {
					t.Fatal(err)
				}
				if len(objects) != 1 {
					t.Fatalf("page %d: got %d objects, want 1", i, len(objects))
				}
				key := objects[0].Key()
				if key != want {
					t.Fatalf("page %d: got %q, want %q", i, key, want)
				}
				if key <= marker {
					t.Fatalf("page %d: key %q did not advance past marker %q", i, key, marker)
				}
				marker, token = key, next
			}
			objects, more, _, err := store.List(ctx, "p/", marker, token, "/", 1, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) != 0 || more {
				t.Fatalf("after last page: got %d objects, more=%v; want none", len(objects), more)
			}
		})
	}

	t.Run("list-all-with-delimiter", func(t *testing.T) {
		store, err := newMem("grouped-marker-all", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"p/"}
		for i := 0; i < 999; i++ {
			key := fmt.Sprintf("p/a%04d", i)
			want = append(want, key)
			if err := store.Put(ctx, key, bytes.NewReader([]byte("x"))); err != nil {
				t.Fatalf("put %q: %s", key, err)
			}
		}
		for _, key := range []string{"p/m/x", "p/z"} {
			if err := store.Put(ctx, key, bytes.NewReader([]byte("x"))); err != nil {
				t.Fatalf("put %q: %s", key, err)
			}
		}
		want = append(want, "p/m/", "p/m/x", "p/z")
		ch, err := ListAllWithDelimiter(ctx, store, "", "", "", true)
		if err != nil {
			t.Fatalf("list all with delimiter: %s", err)
		}
		var got []string
		for obj := range ch {
			if obj == nil {
				t.Fatal("list all with delimiter returned nil object")
			}
			got = append(got, obj.Key())
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("keys: got %d entries, want %d;\ngot:  %q\nwant: %q", len(got), len(want), got, want)
		}
	})
}
