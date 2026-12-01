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
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
)

type blockingGetStorage struct {
	object.ObjectStorage
	started chan struct{}
	unblock chan struct{}
	once    sync.Once
}

func (s *blockingGetStorage) Get(ctx context.Context, key string, off, limit int64, getters ...object.AttrGetter) (io.ReadCloser, error) {
	s.once.Do(func() { close(s.started) })
	<-s.unblock
	return s.ObjectStorage.Get(ctx, key, off, limit, getters...)
}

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

	t.Run("close releases concurrent tokens", func(t *testing.T) {
		const bSize = 4096
		content := make([]byte, bSize*4)
		utils.RandRead(content)
		if err := a.Put(ctx, key, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}

		conc := make(chan int, 2)
		for i := 0; i < 4; i++ {
			pr := newParallelDownloader(a, key, int64(len(content)), bSize, conc)
			buf := make([]byte, 1)
			readDone := make(chan error, 1)
			go func() {
				_, err := pr.Read(buf)
				readDone <- err
			}()
			select {
			case err := <-readDone:
				if err != nil {
					t.Fatalf("iter %d: unexpected read error: %v", i, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("iter %d: Read timed out (concurrent tokens leaked)", i)
			}
			pr.Close()
			pr.Close() // idempotent
		}

		deadline := time.Now().Add(2 * time.Second)
		for len(conc) > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(conc) != 0 {
			t.Fatalf("expected 0 tokens held in concurrent channel, got %d", len(conc))
		}
	})

	t.Run("close wakes blocked read", func(t *testing.T) {
		const bSize = 4096
		content := make([]byte, bSize*2)
		utils.RandRead(content)
		if err := a.Put(ctx, key, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}

		bs := &blockingGetStorage{
			ObjectStorage: a,
			started:       make(chan struct{}),
			unblock:       make(chan struct{}),
		}
		conc := make(chan int, 2)
		pr := newParallelDownloader(bs, key, int64(len(content)), bSize, conc)

		readErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, err := pr.Read(buf)
			readErr <- err
		}()

		select {
		case <-bs.started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Get to start")
		}
		time.Sleep(20 * time.Millisecond)
		pr.Close()

		select {
		case err := <-readErr:
			if err == nil {
				t.Fatal("expected error from Read after Close")
			}
		case <-time.After(2 * time.Second):
			close(bs.unblock)
			t.Fatal("Read remained blocked after Close")
		}

		close(bs.unblock)
		deadline := time.Now().Add(2 * time.Second)
		for len(conc) > 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if len(conc) != 0 {
			t.Fatalf("expected 0 tokens held in concurrent channel, got %d", len(conc))
		}
	})
}
