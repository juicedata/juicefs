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

package fs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
)

type reloadTestMeta struct {
	meta.Meta
	reload func(*meta.Format) error
}

func (m *reloadTestMeta) OnReload(fn func(*meta.Format) error) {
	m.reload = fn
}

type shutdownTrackingStorage struct {
	object.ObjectStorage
	shutdowns *atomic.Int32
}

func (s *shutdownTrackingStorage) Shutdown() {
	s.shutdowns.Add(1)
}

func TestReloadableStorage(t *testing.T) {
	const storage = "reload-test"
	var created int
	var createErr error
	object.Register(storage, func(bucket, accessKey, secretKey, token string) (object.ObjectStorage, error) {
		if secretKey != "test-secret" {
			t.Errorf("storage constructor did not receive the decrypted secret key")
		}
		created++
		if createErr != nil {
			return nil, createErr
		}
		return object.CreateStorage("mem", bucket, accessKey, secretKey, token)
	})
	plain := meta.Format{Name: "vol", Storage: storage, Bucket: "original", SecretKey: "test-secret"}
	format := plain
	if err := format.Encrypt(); err != nil {
		t.Fatal(err)
	}
	bucket := "first"
	m := &reloadTestMeta{}
	blob, err := NewReloadableStorage(&format, m, func(f *meta.Format) {
		f.Bucket = bucket
		f.UploadLimit = 42
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { object.Shutdown(blob) })
	if blob.String() != "mem://first/vol/" || format.Bucket != "original" {
		t.Fatalf("initial storage %s, format bucket %q", blob, format.Bucket)
	}

	updated := plain
	if err := updated.Encrypt(); err != nil {
		t.Fatal(err)
	}
	if err := m.reload(updated.Clone()); err != nil || created != 1 {
		t.Fatalf("reloading the same credentials: %v, %d create calls", err, created)
	}

	bucket = "second"
	createErr = errors.New("temporary storage error")
	if err := m.reload(updated.Clone()); !errors.Is(err, createErr) || blob.String() != "mem://first/vol/" {
		t.Fatalf("failed reload: %v, storage %s", err, blob)
	}
	createErr = nil
	if err := m.reload(&updated); err != nil || blob.String() != "mem://second/vol/" {
		t.Fatalf("retried reload: %v, storage %s", err, blob)
	}
	if updated.UploadLimit != 42 || !updated.KeyEncrypted {
		t.Fatalf("reload callback did not preserve patched limits and encrypted credentials")
	}

	t.Run("concurrent reload", func(t *testing.T) {
		const raceStorage = "reload-race-test"
		var shutdowns atomic.Int32
		object.Register(raceStorage, func(bucket, accessKey, secretKey, token string) (object.ObjectStorage, error) {
			s, err := object.CreateStorage("mem", bucket, accessKey, secretKey, token)
			if err != nil {
				return nil, err
			}
			return &shutdownTrackingStorage{ObjectStorage: s, shutdowns: &shutdowns}, nil
		})

		rm := &reloadTestMeta{}
		initial := meta.Format{Name: "vol", Storage: raceStorage, Bucket: "bucket-0"}
		rb, err := NewReloadableStorage(&initial, rm, nil)
		if err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		stop := make(chan struct{})
		var ioWG sync.WaitGroup
		for worker := 0; worker < 4; worker++ {
			ioWG.Add(1)
			go func(id int) {
				defer ioWG.Done()
				key := fmt.Sprintf("k-%d", id)
				payload := []byte("hello")
				for {
					select {
					case <-stop:
						return
					default:
					}
					_ = rb.String()
					_ = rb.Limits()
					if err := rb.Put(ctx, key, bytes.NewReader(payload)); err == nil {
						if r, err := rb.Get(ctx, key, 0, -1); err == nil {
							_, _ = io.ReadAll(r)
							_ = r.Close()
						}
						_, _ = rb.Head(ctx, key)
						_, _, _, _ = rb.List(ctx, "k-", "", "", "", 10, false)
						_ = rb.Delete(ctx, key)
					}
				}
			}(worker)
		}

		var reloadWG sync.WaitGroup
		for r := 0; r < 2; r++ {
			reloadWG.Add(1)
			go func(id int) {
				defer reloadWG.Done()
				for i := 0; i < 50; i++ {
					f := meta.Format{
						Name:    "vol",
						Storage: raceStorage,
						Bucket:  fmt.Sprintf("bucket-%d-%d", id, i),
					}
					if err := rm.reload(&f); err != nil {
						t.Errorf("reload failed: %v", err)
						return
					}
				}
			}(r)
		}
		reloadWG.Wait()
		close(stop)
		ioWG.Wait()

		finalFmt := meta.Format{Name: "vol", Storage: raceStorage, Bucket: "bucket-final"}
		if err := rm.reload(&finalFmt); err != nil {
			t.Fatalf("final reload failed: %v", err)
		}
		if rb.String() != "mem://bucket-final/vol/" {
			t.Fatalf("unexpected final storage: %s", rb.String())
		}
		if err := rb.Put(ctx, "final", bytes.NewReader([]byte("ok"))); err != nil {
			t.Fatalf("put after reload: %v", err)
		}
		rc, err := rb.Get(ctx, "final", 0, -1)
		if err != nil {
			t.Fatalf("get after reload: %v", err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(got) != "ok" {
			t.Fatalf("read after reload: %q, err=%v", got, err)
		}

		object.Shutdown(rb)
		if shutdowns.Load() != 1 {
			t.Fatalf("expected 1 shutdown call, got %d", shutdowns.Load())
		}
	})
}
