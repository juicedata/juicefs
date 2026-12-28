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

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
)

type destroyPagedStore struct {
	object.ObjectStorage
}

func (s *destroyPagedStore) List(ctx context.Context, prefix, marker, token, delimiter string, limit int64, followLink bool) ([]object.Object, bool, string, error) {
	if marker == prefix+"a" {
		return nil, false, "", errors.New("injected page failure")
	}
	return s.ObjectStorage.List(ctx, prefix, marker, token, delimiter, 1, followLink)
}

func TestDestroyListFailure(t *testing.T) {
	store, err := object.CreateStorage("mem", "page", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	const storage = "destroy-list-test"
	object.Register(storage, func(bucket, accessKey, secretKey, token string) (object.ObjectStorage, error) {
		return &destroyPagedStore{store}, nil
	})
	for _, key := range []string{"probe/a", "probe/y"} {
		if err := store.Put(t.Context(), key, strings.NewReader("data")); err != nil {
			t.Fatal(err)
		}
	}

	uri := "sqlite3://" + filepath.Join(t.TempDir(), "test.db")
	m := meta.NewClient(uri, nil)
	defer m.Shutdown()
	format := meta.Format{Name: "probe", UUID: "test-uuid", Storage: storage}
	if err := m.Init(&format, false); err != nil {
		t.Fatal(err)
	}

	args := []string{"", "destroy", "--yes", uri, format.UUID}
	if err := Main(args); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("expected incomplete cleanup error, got %v", err)
	}
	if _, err := store.Head(t.Context(), "probe/a"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first page object should be deleted, got %v", err)
	}
	if _, err := store.Head(t.Context(), "probe/y"); err != nil {
		t.Fatalf("second page object should remain: %v", err)
	}
	got, err := m.Load(true)
	if err != nil || got.UUID != format.UUID {
		t.Fatalf("expected original volume after failed destroy, got %v, %v", got, err)
	}

	if err := Main(args); err != nil {
		t.Fatalf("retry destroy: %v", err)
	}
	if _, err := store.Head(t.Context(), "probe/y"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remaining object should be deleted, got %v", err)
	}
	if _, err := m.Load(true); !errors.Is(err, meta.ErrNotFormatted) {
		t.Fatalf("expected metadata reset after retry, got %v", err)
	}
}
