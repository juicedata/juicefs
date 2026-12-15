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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type uploadListStore struct {
	ObjectStorage
}

func (uploadListStore) ListUploads(_ context.Context, marker string) ([]*PendingPart, string, error) {
	switch marker {
	case "":
		return []*PendingPart{{Key: "a"}, {Key: "other/file"}}, "other/file", nil
	case "other/file":
		return []*PendingPart{
			{Key: "vol/file", UploadID: "id", Created: time.Unix(1, 0)},
			{Key: "vol/sub/file"},
			{Key: "vol2/file"},
		}, "", nil
	default:
		return nil, "", context.Canceled
	}
}

func TestPrefixListUploads(t *testing.T) {
	store := WithPrefix(uploadListStore{}, "vol/")
	parts, marker, err := store.ListUploads(t.Context(), "")
	require.NoError(t, err)
	require.Empty(t, parts)
	require.Equal(t, "other/file", marker)

	parts, marker, err = store.ListUploads(t.Context(), marker)
	require.NoError(t, err)
	require.Equal(t, []*PendingPart{
		{Key: "file", UploadID: "id", Created: time.Unix(1, 0)},
		{Key: "sub/file"},
	}, parts)
	require.Empty(t, marker)

	_, _, err = store.ListUploads(t.Context(), "invalid")
	require.ErrorIs(t, err, context.Canceled)

	parts, _, err = WithPrefix(uploadListStore{}, "").ListUploads(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, []*PendingPart{{Key: "a"}, {Key: "other/file"}}, parts)
}

func TestDirStorage(t *testing.T) {
	base, _ := CreateStorage("mem", "bucket", "", "", "")

	tests := []struct {
		name    string
		storage func() ObjectStorage
		wantStr string
	}{
		{
			name:    "withPrefix_dir",
			storage: func() ObjectStorage { return WithPrefix(base, "subdir/") },
			wantStr: base.String() + "subdir/",
		},
		{
			name:    "withPrefix_file",
			storage: func() ObjectStorage { return WithPrefix(base, "subdir/file") },
			wantStr: base.String() + "subdir/",
		},
		{
			name:    "withPrefix_toplevel_file",
			storage: func() ObjectStorage { return WithPrefix(base, "file") },
			wantStr: base.String(),
		},
		{
			name:    "withPrefix_empty",
			storage: func() ObjectStorage { return WithPrefix(base, "") },
			wantStr: base.String(),
		},
		{
			name:    "withPrefix_nested_file",
			storage: func() ObjectStorage { return WithPrefix(base, "a/b/c") },
			wantStr: base.String() + "a/b/",
		},
		{
			name: "filestore_dir",
			storage: func() ObjectStorage {
				fs, _ := CreateStorage("file", "/tmp/", "", "", "")
				return fs
			},
			wantStr: "file:///tmp/",
		},
		{
			name: "filestore_file",
			storage: func() ObjectStorage {
				return &filestore{root: "/tmp/target"}
			},
			wantStr: "file:///tmp/",
		},
		{
			name: "withRetry_filestore_file",
			storage: func() ObjectStorage {
				return WithRetry(&filestore{root: "/tmp/target"})
			},
			wantStr: "file:///tmp/",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.storage()
			got := DirStorage(s)
			if got.String() != tc.wantStr {
				t.Errorf("DirStorage(%q).String() = %q, want %q", s.String(), got.String(), tc.wantStr)
			}
		})
	}
}
