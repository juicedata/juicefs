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
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/stretchr/testify/require"
)

type passthroughWrapper struct {
	ObjectStorage
}

type fullCapStub struct {
	*filestore
	tiers       tierStorage
	shutdowns   int
	streamKeys  []string
	streamBytes []byte
}

func (s *fullCapStub) InitTiers(init Tiers) error {
	return s.tiers.InitTiers(init)
}

func (s *fullCapStub) GetTier(ctx context.Context) Tier {
	return s.tiers.GetTier(ctx)
}

func (s *fullCapStub) Shutdown() {
	s.shutdowns++
}

func (s *fullCapStub) UploadPartStream(key string, uploadID string, num int, in io.Reader) (*Part, error) {
	data, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	s.streamKeys = append(s.streamKeys, key)
	s.streamBytes = data
	return &Part{Num: num, Size: len(data)}, nil
}

type interceptingWrapper struct {
	ObjectStorage
	calls []string
}

func (w *interceptingWrapper) Chtimes(key string, mtime time.Time) error {
	w.calls = append(w.calls, "chtimes:"+key)
	return w.ObjectStorage.Chtimes(key, mtime)
}

func (w *interceptingWrapper) Symlink(oldName, newName string) error {
	w.calls = append(w.calls, "symlink:"+oldName+"->"+newName)
	return w.ObjectStorage.Symlink(oldName, newName)
}

func (w *interceptingWrapper) Readlink(name string) (string, error) {
	w.calls = append(w.calls, "readlink:"+name)
	return w.ObjectStorage.Readlink(name)
}

func (w *interceptingWrapper) UploadPartStream(key string, uploadID string, num int, in io.Reader) (*Part, error) {
	w.calls = append(w.calls, "stream:"+key)
	return w.ObjectStorage.UploadPartStream(key, uploadID, num, in)
}

func TestWrapperCapabilities(t *testing.T) {
	ctx := context.Background()
	enc, err := NewDataEncryptor(NewRSAEncryptor(rsaKey), AES256GCM_RSA)
	require.NoError(t, err)

	t.Run("nil helpers", func(t *testing.T) {
		Shutdown(nil)
		InitStorageTiers(nil, NewTiers("STANDARD_IA"))
		require.False(t, IsFileSystem(nil))
	})

	t.Run("non-filesystem wrapped with prefix and chunked encryption", func(t *testing.T) {
		mem, err := CreateStorage("mem", "", "", "", "")
		require.NoError(t, err)
		wrapped := NewChunkedEncrypted(WithPrefix(&passthroughWrapper{mem}, "p/"), enc)

		require.False(t, wrapped.Limits().IsFileSystem)
		require.False(t, IsFileSystem(wrapped))
		require.False(t, wrapped.Limits().SupportSymlink)
		require.ErrorIs(t, wrapped.Chmod("a", 0644), utils.ErrNotSUP)
		require.ErrorIs(t, wrapped.Symlink("x", "y"), utils.ErrNotSUP)
		_, err = wrapped.UploadPartStream("a", "u", 1, bytes.NewReader(nil))
		require.ErrorIs(t, err, utils.ErrNotSUP)
	})

	t.Run("filesystem prefix accumulation and wrapper order independence", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			wrap func(ObjectStorage) ObjectStorage
		}{
			{
				name: "prefix_outside_passthrough",
				wrap: func(s ObjectStorage) ObjectStorage {
					return WithPrefix(&passthroughWrapper{WithPrefix(s, "a/")}, "b/")
				},
			},
			{
				name: "passthrough_outside_chunked_encrypted_and_prefix",
				wrap: func(s ObjectStorage) ObjectStorage {
					return &passthroughWrapper{NewChunkedEncrypted(WithPrefix(WithPrefix(s, "a/"), "b/"), enc)}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				fsStore, err := CreateStorage("file", root+"/", "", "", "")
				require.NoError(t, err)
				stub := &fullCapStub{filestore: fsStore.(*filestore)}
				s := tc.wrap(stub)

				require.True(t, s.Limits().IsFileSystem)
				require.True(t, IsFileSystem(s))
				require.True(t, s.Limits().SupportSymlink)

				require.NoError(t, s.Put(ctx, "sub/file.txt", bytes.NewReader([]byte("hello"))))
				realPath := filepath.Join(root, "a", "b", "sub", "file.txt")
				require.FileExists(t, realPath)

				require.NoError(t, s.Chmod("sub/file.txt", 0600))
				info, err := os.Stat(realPath)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0600), info.Mode().Perm())

				mtime := time.Unix(1700000000, 0)
				require.NoError(t, s.Chtimes("sub/file.txt", mtime))
				info, err = os.Stat(realPath)
				require.NoError(t, err)
				require.Equal(t, mtime.Unix(), info.ModTime().Unix())

				require.NoError(t, s.Symlink("file.txt", "sub/link.txt"))
				target, err := s.Readlink("sub/link.txt")
				require.NoError(t, err)
				require.Equal(t, "file.txt", target)
				rawTarget, err := os.Readlink(filepath.Join(root, "a", "b", "sub", "link.txt"))
				require.NoError(t, err)
				require.Equal(t, "file.txt", rawTarget)

				Shutdown(s)
				require.Equal(t, 1, stub.shutdowns)
			})
		}
	})

	t.Run("whole-object encrypted blocks namespace and stream but keeps shutdown and tiers", func(t *testing.T) {
		root := t.TempDir()
		fsStore, err := CreateStorage("file", root+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}
		s := NewEncrypted(WithPrefix(&passthroughWrapper{stub}, "vol/"), enc)

		require.False(t, s.Limits().IsFileSystem)
		require.False(t, IsFileSystem(s))
		require.False(t, s.Limits().SupportSymlink)
		require.ErrorIs(t, s.Chmod("k", 0600), utils.ErrNotSUP)
		require.ErrorIs(t, s.Chown("k", "u", "g"), utils.ErrNotSUP)
		require.ErrorIs(t, s.Chtimes("k", time.Now()), utils.ErrNotSUP)
		require.ErrorIs(t, s.Symlink("old", "new"), utils.ErrNotSUP)
		_, err = s.Readlink("new")
		require.ErrorIs(t, err, utils.ErrNotSUP)
		_, err = s.UploadPartStream("k", "u", 1, bytes.NewReader([]byte("plain")))
		require.ErrorIs(t, err, utils.ErrNotSUP)

		tiers := NewTiers("STANDARD_IA")
		require.NoError(t, s.InitTiers(tiers))
		require.Equal(t, "STANDARD_IA", s.GetTier(ctx).Sc)

		Shutdown(s)
		require.Equal(t, 1, stub.shutdowns)
	})

	t.Run("upload part stream prefixes through passthrough and blocks chunked encryption", func(t *testing.T) {
		fsStore, err := CreateStorage("file", t.TempDir()+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}

		prefixed := &passthroughWrapper{WithPrefix(stub, "dir/")}
		part, err := prefixed.UploadPartStream("obj", "uid", 2, bytes.NewReader([]byte("payload")))
		require.NoError(t, err)
		require.Equal(t, 2, part.Num)
		require.Equal(t, []string{"dir/obj"}, stub.streamKeys)
		require.Equal(t, []byte("payload"), stub.streamBytes)

		encStore := NewChunkedEncrypted(prefixed, enc)
		_, err = encStore.UploadPartStream("obj", "uid", 1, bytes.NewReader([]byte("secret")))
		require.ErrorIs(t, err, utils.ErrNotSUP)
	})

	t.Run("sharded shutdown tiers and non-fs limits", func(t *testing.T) {
		fs1, _ := CreateStorage("file", t.TempDir()+"/", "", "", "")
		fs2, _ := CreateStorage("file", t.TempDir()+"/", "", "", "")
		s1 := &fullCapStub{filestore: fs1.(*filestore)}
		s2 := &fullCapStub{filestore: fs2.(*filestore)}
		sh := WithPrefix(&sharded{stores: []ObjectStorage{&passthroughWrapper{s1}, s2}}, "vol/")

		require.False(t, sh.Limits().IsFileSystem)
		require.False(t, sh.Limits().SupportSymlink)
		require.ErrorIs(t, sh.Chmod("k", 0600), utils.ErrNotSUP)
		require.NoError(t, sh.InitTiers(NewTiers("GLACIER")))
		require.Equal(t, "GLACIER", sh.GetTier(ctx).Sc)

		Shutdown(sh)
		require.Equal(t, 1, s1.shutdowns)
		require.Equal(t, 1, s2.shutdowns)
	})

	t.Run("outer wrapper can intercept optional operations without bypass", func(t *testing.T) {
		fsStore, err := CreateStorage("file", t.TempDir()+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}
		w := &interceptingWrapper{ObjectStorage: WithPrefix(stub, "p/")}

		require.NoError(t, w.Put(ctx, "k", bytes.NewReader([]byte("v"))))
		require.NoError(t, w.Chtimes("k", time.Unix(1700000000, 0)))
		require.NoError(t, w.Symlink("k", "l"))
		target, err := w.Readlink("l")
		require.NoError(t, err)
		require.Equal(t, "k", target)
		_, err = w.UploadPartStream("k", "u", 1, bytes.NewReader([]byte("data")))
		require.NoError(t, err)
		require.Equal(t, []string{"chtimes:k", "symlink:k->l", "readlink:l", "stream:k"}, w.calls)
	})
}
