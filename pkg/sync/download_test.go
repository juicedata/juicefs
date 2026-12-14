/*
 * JuiceFS, Copyright 2022 Juicedata, Inc.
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

package sync

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

func TestDownload(t *testing.T) {
	key := "testDownload"
	tmpDir := t.TempDir() + "/"
	a, _ := object.CreateStorage("file", tmpDir, "", "", "")
	type config struct {
		concurrent int
		fsize      int64
	}
	type tcase struct {
		config
		tfunc func(t *testing.T, pr *parallelDownloader, content []byte)
	}

	tcases := []tcase{
		{config: config{fsize: downloadBufSize*3 + 100, concurrent: 4}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res, err := io.ReadAll(pr)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(res, content) {
				t.Fatalf("get wrong content by io.ReadAll")
			}
		}},

		{config: config{fsize: 97340326, concurrent: 4}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res, err := io.ReadAll(pr)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(res, content) {
				t.Fatalf("get wrong content by io.ReadAll")
			}
		}},

		{config: config{fsize: downloadBufSize*3 + 100, concurrent: 5}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res, err := io.ReadAll(pr)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(res, content) {
				t.Fatalf("get wrong content by io.ReadAll")
			}
		}},

		{config: config{fsize: 1, concurrent: 5}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res := make([]byte, 1)
			n, err := pr.Read(res)
			if err != nil || n != 1 || res[0] != content[0] {
				t.Fatalf("read 1 byte should succeed")
			}
			n, err = pr.Read(res)
			if err != io.EOF || n != 0 {
				t.Fatalf("err should be io.EOF or n should equal 0, but got %s %d", err, n)
			}
		}},

		{config: config{fsize: 2, concurrent: 5}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res := make([]byte, 1)
			n, err := pr.Read(res)
			if err != nil || n != 1 || res[0] != content[0] {
				t.Fatalf("read 1 byte should succeed")
			}
			n, err = pr.Read(res)
			if err != nil || n != 1 || res[0] != content[1] {
				t.Fatalf("read 1 byte should succeed")
			}
			n, err = pr.Read(res)
			if err != io.EOF || n != 0 {
				t.Fatalf("err should be io.EOF or n should equal 0, but got %s %d", err, n)
			}
		}},

		{config: config{fsize: 2, concurrent: 1}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res := make([]byte, 1)
			n, err := pr.Read(res)

			if err != nil || n != 1 || res[0] != content[0] {
				t.Fatalf("read 1 byte should succeed")
			}
			n, err = pr.Read(res)
			if err != nil || n != 1 || res[0] != content[1] {
				t.Fatalf("read 1 byte should succeed")
			}
			n, err = pr.Read(res)
			if err != io.EOF || n != 0 {
				t.Fatalf("err should be io.EOF or n should equal 0, but got %s %d", err, n)
			}
		}},

		{config: config{fsize: downloadBufSize * 20, concurrent: 3}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			resSize := 4 * downloadBufSize
			res := make([]byte, 4*downloadBufSize)
			n, err := io.ReadFull(pr, res)

			if err != nil || n != resSize || res[0] != content[0] {
				t.Fatalf("read %v byte should succeed, but got %d, %s", resSize, n, err)
			}
			n, err = io.ReadFull(pr, res)
			if err != nil || n != resSize || res[0] != content[resSize] {
				t.Fatalf("read %v byte should succeed, but got %d, %s", resSize, n, err)
			}
			_ = a.Delete(ctx, key)
			n, err = io.ReadFull(pr, res)
			n, err = io.ReadFull(pr, res)
			if !os.IsNotExist(err) {
				t.Fatalf("err should be ErrNotExist, but got %d, %s", n, err)
			}
		}},

		{config: config{fsize: 0, concurrent: 5}, tfunc: func(t *testing.T, pr *parallelDownloader, content []byte) {
			defer pr.Close()
			res := make([]byte, 1)
			n, err := pr.Read(res)
			if err != io.EOF || n != 0 {
				t.Fatalf("err should be io.EOF or n should equal 0, but got %s %d", err, n)
			}
		}},
	}

	for _, c := range tcases {
		content := make([]byte, c.config.fsize)
		utils.RandRead(content)
		_ = a.Put(ctx, key, bytes.NewReader(content))
		c.tfunc(t, newParallelDownloader(a, key, c.config.fsize, downloadBufSize, make(chan int, c.concurrent)), content)
	}

	downloader := newParallelDownloader(a, "notExist", 10*downloadBufSize, downloadBufSize, make(chan int, 5))
	res := make([]byte, 1)
	n, err := downloader.Read(res)
	if !os.IsNotExist(err) || n != 0 {
		t.Fatalf("err should be ErrNotExist or n should equal 0, but got %s %d", err, n)
	}
}

type downloadTestStore struct {
	object.ObjectStorage
	get func(off, size int64) (io.ReadCloser, error)
}

func (s *downloadTestStore) Get(_ context.Context, _ string, off, size int64, _ ...object.AttrGetter) (io.ReadCloser, error) {
	return s.get(off, size)
}

func TestDownloadClose(t *testing.T) {
	savedCopiedBytes := copiedBytes
	copiedBytes = nil
	t.Cleanup(func() { copiedBytes = savedCopiedBytes })

	content := []byte("abcdef")
	src := &downloadTestStore{get: func(off, size int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(content[off : off+size])), nil
	}}

	for _, tc := range []struct {
		name              string
		size, read, slots int
	}{
		{"partial and blocked", 6, 1, 2},
		{"complete", 6, 6, 2},
		{"empty", 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sem := make(chan int, tc.slots)
				r := newParallelDownloader(src, "key", int64(tc.size), 2, sem)
				if _, err := io.ReadFull(r, make([]byte, tc.read)); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				r.Close()
				r.Close()
				synctest.Wait()
				if n := len(sem); n != 0 {
					t.Fatalf("Close retained %d slots", n)
				}

				next := newParallelDownloader(src, "key", int64(len(content)), 2, sem)
				defer next.Close()
				if data, err := io.ReadAll(next); err != nil || !bytes.Equal(data, content) {
					t.Fatalf("read using released slots: data=%q err=%v", data, err)
				}
			})
		})
	}

	t.Run("slots held by another copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sem := make(chan int, 1)
			sem <- 1
			r := newParallelDownloader(src, "key", int64(len(content)), 2, sem)
			go func() {
				synctest.Wait() // Both Read and the scheduler are blocked.
				r.Close()
			}()
			if n, err := r.Read(make([]byte, 1)); n != 0 || err == nil {
				t.Fatalf("blocked Read returned %d, %v after Close", n, err)
			}
			if n := len(sem); n != 1 {
				t.Fatalf("Close released another copy's slot: got %d", n)
			}
		})
	})

	t.Run("close while reading a prefetched block", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			data := bytes.Repeat([]byte("x"), 1<<20)
			store := &downloadTestStore{get: func(_, _ int64) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(data)), nil
			}}
			for _, size := range []int{len(data), len(data) / 2} {
				sem := make(chan int, 2)
				sem <- 1 // Another copy holds this slot.
				r := newParallelDownloader(store, "key", int64(len(data)), downloadBufSize, sem)
				buf := make([]byte, size)
				synctest.Wait()
				go r.Close()
				n, err := r.Read(buf)
				synctest.Wait()
				if err != nil {
					if n != 0 || err != r.err {
						t.Fatalf("Read returned %d, %v after Close", n, err)
					}
				} else if n != size || !bytes.Equal(buf, data[:size]) {
					t.Fatalf("unexpected data from Read: got %d bytes, want %d", n, size)
				}
				if n := len(sem); n != 1 {
					t.Fatalf("Read and Close left %d slots occupied, want 1", n)
				}
			}
		})
	})

	for _, name := range []string{"inflight", "download error"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				store := &downloadTestStore{get: func(off, size int64) (io.ReadCloser, error) {
					if off == 0 {
						<-release
						if name == "download error" {
							return nil, syscall.EACCES
						}
					}
					return src.get(off, size)
				}}
				sem := make(chan int, 3)
				r := newParallelDownloader(store, "key", int64(len(content)), 2, sem)
				synctest.Wait()
				if name == "download error" {
					close(release)
					if _, err := r.Read(make([]byte, 1)); !errors.Is(err, syscall.EACCES) {
						t.Fatalf("Read: %v", err)
					}
					r.Close()
				} else {
					r.Close()
					close(release)
				}
				synctest.Wait()
				if n := len(sem); n != 0 {
					t.Fatalf("Close retained %d slots", n)
				}
			})
		})
	}

	t.Run("concurrent errors", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const blocks = 32
			release := make(chan struct{})
			store := &downloadTestStore{get: func(_, _ int64) (io.ReadCloser, error) {
				<-release
				return nil, syscall.EACCES
			}}
			sem := make(chan int, blocks)
			r := newParallelDownloader(store, "key", blocks, 1, sem)
			defer r.Close()
			synctest.Wait()
			close(release)
			for i := 0; i < 1000; i++ {
				if _, err := r.Read(make([]byte, 1)); !errors.Is(err, syscall.EACCES) {
					t.Fatalf("Read: %v", err)
				}
			}
			synctest.Wait()
			if n := len(sem); n != 0 {
				t.Fatalf("failed downloads retained %d slots", n)
			}
		})
	})
}
