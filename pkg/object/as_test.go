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

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

type passthroughWrapper struct {
	ObjectStorage
}

func (p *passthroughWrapper) Unwrap() ObjectStorage {
	return p.ObjectStorage
}

type customCap interface {
	CustomOp() string
}

type fullCapStub struct {
	*filestore
	tierStorage
	shutdowns   int
	streamKeys  []string
	streamBytes []byte
}

func (s *fullCapStub) Shutdown() {
	s.shutdowns++
}

func (s *fullCapStub) UploadPartStream(ctx context.Context, key string, uploadID string, num int, in io.Reader) (*Part, error) {
	data, err := io.ReadAll(in)
	if err != nil {
		return nil, err
	}
	s.streamKeys = append(s.streamKeys, key)
	s.streamBytes = data
	return &Part{Num: num, Size: len(data)}, nil
}

func (s *fullCapStub) CustomOp() string {
	return "ok"
}

type overridingWrapper struct {
	passthroughWrapper
	calls []string
}

func (w *overridingWrapper) Chtimes(key string, mtime time.Time) error {
	w.calls = append(w.calls, "chtimes:"+key)
	return nil
}

func (w *overridingWrapper) Symlink(oldName, newName string) error {
	w.calls = append(w.calls, "symlink:"+oldName+"->"+newName)
	return nil
}

func (w *overridingWrapper) Readlink(name string) (string, error) {
	w.calls = append(w.calls, "readlink:"+name)
	return "target", nil
}

func (w *overridingWrapper) UploadPartStream(ctx context.Context, key string, uploadID string, num int, in io.Reader) (*Part, error) {
	w.calls = append(w.calls, "stream:"+key)
	return &Part{Num: num}, nil
}

func TestAsCapabilities(t *testing.T) {
	ctx := context.Background()
	enc, err := NewDataEncryptor(NewRSAEncryptor(rsaKey), AES256GCM_RSA)
	require.NoError(t, err)

	t.Run("nil storage", func(t *testing.T) {
		Shutdown(nil)
		InitStorageTiers(nil, NewTiers("STANDARD_IA"))
		require.False(t, IsFileSystem(nil))
		_, ok := As[FileSystem](nil)
		require.False(t, ok)
		_, ok = As[SupportSymlink](nil)
		require.False(t, ok)
		_, ok = As[MtimeChanger](nil)
		require.False(t, ok)
		_, ok = As[SupportUploadPartStream](nil)
		require.False(t, ok)
		_, ok = As[SupportTier](nil)
		require.False(t, ok)
		_, ok = As[Shutdownable](nil)
		require.False(t, ok)
	})

	t.Run("non-filesystem wrapped with prefix and chunked encryption", func(t *testing.T) {
		mem, err := CreateStorage("mem", "", "", "", "")
		require.NoError(t, err)
		wrapped := NewChunkedEncrypted(WithPrefix(&passthroughWrapper{mem}, "p/"), enc)

		require.False(t, IsFileSystem(wrapped))
		_, ok := As[FileSystem](wrapped)
		require.False(t, ok)
		_, ok = As[SupportSymlink](wrapped)
		require.False(t, ok)
		_, ok = As[MtimeChanger](wrapped)
		require.False(t, ok)
		_, ok = As[SupportUploadPartStream](wrapped)
		require.False(t, ok)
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

				require.True(t, IsFileSystem(s))
				fs, ok := As[FileSystem](s)
				require.True(t, ok)
				sl, ok := As[SupportSymlink](s)
				require.True(t, ok)
				mc, ok := As[MtimeChanger](s)
				require.True(t, ok)

				require.NoError(t, s.Put(ctx, "sub/file.txt", bytes.NewReader([]byte("hello"))))
				realPath := filepath.Join(root, "a", "b", "sub", "file.txt")
				require.FileExists(t, realPath)

				require.NoError(t, fs.Chmod("sub/file.txt", 0600))
				info, err := os.Stat(realPath)
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0600), info.Mode().Perm())

				mtime := time.Unix(1700000000, 0)
				require.NoError(t, mc.Chtimes("sub/file.txt", mtime))
				info, err = os.Stat(realPath)
				require.NoError(t, err)
				require.Equal(t, mtime.Unix(), info.ModTime().Unix())

				require.NoError(t, sl.Symlink("file.txt", "sub/link.txt"))
				target, err := sl.Readlink("sub/link.txt")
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

		require.False(t, IsFileSystem(s))
		_, ok := As[FileSystem](s)
		require.False(t, ok)
		_, ok = As[SupportSymlink](s)
		require.False(t, ok)
		_, ok = As[MtimeChanger](s)
		require.False(t, ok)
		_, ok = As[SupportUploadPartStream](s)
		require.False(t, ok)

		tier, ok := As[SupportTier](s)
		require.True(t, ok)
		require.NoError(t, tier.InitTiers(NewTiers("STANDARD_IA")))
		require.Equal(t, "STANDARD_IA", tier.GetTier(ctx).Sc)

		Shutdown(s)
		require.Equal(t, 1, stub.shutdowns)
	})

	t.Run("upload part stream prefixes through passthrough and blocks chunked encryption", func(t *testing.T) {
		fsStore, err := CreateStorage("file", t.TempDir()+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}

		prefixed := &passthroughWrapper{WithPrefix(stub, "dir/")}
		ups, ok := As[SupportUploadPartStream](prefixed)
		require.True(t, ok)
		part, err := ups.UploadPartStream(ctx, "obj", "uid", 2, bytes.NewReader([]byte("payload")))
		require.NoError(t, err)
		require.Equal(t, 2, part.Num)
		require.Equal(t, []string{"dir/obj"}, stub.streamKeys)
		require.Equal(t, []byte("payload"), stub.streamBytes)

		encStore := NewChunkedEncrypted(prefixed, enc)
		_, ok = As[SupportUploadPartStream](encStore)
		require.False(t, ok)
	})

	t.Run("sharded shutdown and tiers", func(t *testing.T) {
		fs1, _ := CreateStorage("file", t.TempDir()+"/", "", "", "")
		fs2, _ := CreateStorage("file", t.TempDir()+"/", "", "", "")
		s1 := &fullCapStub{filestore: fs1.(*filestore)}
		s2 := &fullCapStub{filestore: fs2.(*filestore)}
		sh := WithPrefix(&sharded{stores: []ObjectStorage{&passthroughWrapper{s1}, s2}}, "vol/")

		require.False(t, IsFileSystem(sh))
		_, ok := As[SupportSymlink](sh)
		require.False(t, ok)

		tier, ok := As[SupportTier](sh)
		require.True(t, ok)
		require.NoError(t, tier.InitTiers(NewTiers("GLACIER")))
		require.Equal(t, "GLACIER", tier.GetTier(ctx).Sc)

		Shutdown(sh)
		require.Equal(t, 1, s1.shutdowns)
		require.Equal(t, 1, s2.shutdowns)
	})

	t.Run("InitStorageTiers warns only for configured tiers on unsupported storage", func(t *testing.T) {
		hooks := logger.ReplaceHooks(make(logrus.LevelHooks))
		t.Cleanup(func() { logger.ReplaceHooks(hooks) })
		hook := logtest.NewLocal(&logger.Logger)

		mem, err := CreateStorage("mem", "", "", "", "")
		require.NoError(t, err)
		s := WithPrefix(mem, "p/")
		InitStorageTiers(s, NewTiers(""))
		require.Empty(t, hook.AllEntries())

		InitStorageTiers(s, NewTiers("STANDARD_IA"))
		entries := hook.AllEntries()
		require.Len(t, entries, 1)
		require.Equal(t, logrus.WarnLevel, entries[0].Level)
		require.Contains(t, entries[0].Message, "Set storage tier")

		hook.Reset()
		fsStore, err := CreateStorage("file", t.TempDir()+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}
		InitStorageTiers(NewEncrypted(WithPrefix(stub, "p/"), enc), NewTiers("STANDARD_IA"))
		require.Empty(t, hook.AllEntries())
		require.Equal(t, "STANDARD_IA", stub.GetTier(ctx).Sc)
	})

	t.Run("wrapper capability takes precedence and unknown interfaces fail closed across transforming layers", func(t *testing.T) {
		mem, err := CreateStorage("mem", "", "", "", "")
		require.NoError(t, err)
		w := &overridingWrapper{passthroughWrapper: passthroughWrapper{mem}}

		prefixed := WithPrefix(w, "p/")
		require.False(t, IsFileSystem(prefixed))
		mc, ok := As[MtimeChanger](prefixed)
		require.True(t, ok)
		require.NoError(t, mc.Chtimes("k", time.Now()))
		sl, ok := As[SupportSymlink](prefixed)
		require.True(t, ok)
		require.NoError(t, sl.Symlink("old", "l"))
		target, err := sl.Readlink("l")
		require.NoError(t, err)
		require.Equal(t, "target", target)
		ups, ok := As[SupportUploadPartStream](prefixed)
		require.True(t, ok)
		_, err = ups.UploadPartStream(ctx, "k", "u", 1, bytes.NewReader(nil))
		require.NoError(t, err)
		require.Equal(t, []string{"chtimes:p/k", "symlink:old->p/l", "readlink:p/l", "stream:p/k"}, w.calls)

		fsStore, err := CreateStorage("file", t.TempDir()+"/", "", "", "")
		require.NoError(t, err)
		stub := &fullCapStub{filestore: fsStore.(*filestore)}
		c, ok := As[customCap](&passthroughWrapper{stub})
		require.True(t, ok)
		require.Equal(t, "ok", c.CustomOp())
		_, ok = As[customCap](WithPrefix(stub, "p/"))
		require.False(t, ok)
		_, ok = As[customCap](NewChunkedEncrypted(stub, enc))
		require.False(t, ok)
		_, ok = As[customCap](NewEncrypted(stub, enc))
		require.False(t, ok)
	})
}
