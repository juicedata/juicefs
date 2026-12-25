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
package juicefs

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestNewAndClose(t *testing.T) {
	c := newTestClient(t)
	if c.Name() != "test" {
		t.Fatalf("Name() = %q", c.Name())
	}
	mfs, err := c.Gatherer().Gather()
	if err != nil {
		t.Fatalf("Gather: %s", err)
	}
	var found bool
	for _, mf := range mfs {
		if !strings.HasPrefix(mf.GetName(), "juicefs_") {
			t.Fatalf("metric %s has no juicefs_ prefix", mf.GetName())
		}
		found = found || mf.GetName() == "juicefs_go_goroutines"
	}
	if !found {
		t.Fatal("juicefs_go_goroutines not gathered")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %s", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %s", err)
	}
}

func TestUmask(t *testing.T) {
	old := syscall.Umask(027)
	defer syscall.Umask(old)
	c := newTestClient(t)
	if c.umask != 027 {
		t.Fatalf("umask %o, want 027", c.umask)
	}
	if mask := syscall.Umask(old); mask != 027 {
		t.Fatalf("umask changed to %o by New", mask)
	}
}

func TestNewErrors(t *testing.T) {
	metaURL := newTestVolume(t)

	conf := testConfig()
	conf.MaxDeletes = -1
	if _, err := New("test", metaURL, conf); err == nil {
		t.Fatal("negative MaxDeletes: no error")
	}

	conf = testConfig()
	conf.PushLabels = "a:b;c"
	if _, err := New("test", metaURL, conf); err == nil {
		t.Fatal("invalid PushLabels: no error")
	}

	empty := "sqlite3://" + filepath.Join(t.TempDir(), "empty.db")
	if _, err := New("test", empty, testConfig()); err == nil {
		t.Fatal("unformatted volume: no error")
	}
}

func TestPushGateway(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	var auth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	pushed := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(paths)
	}

	conf := testConfig()
	conf.PushGateway = server.URL
	conf.PushInterval = 50 * time.Millisecond
	conf.PushAuth = "user:pass:word"
	conf.PushLabels = "env:test"
	c, err := New("test", newTestVolume(t), conf)
	if err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); pushed() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("no periodic push")
		}
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	n := pushed()
	time.Sleep(3 * conf.PushInterval)
	if pushed() != n {
		t.Fatal("pushing continues after Close")
	}

	mu.Lock()
	defer mu.Unlock()
	last := paths[len(paths)-1]
	for _, want := range []string{"/metrics/job/juicefs", "/vol_name/test", "/env/test", "/mp/sdk-" + strconv.Itoa(os.Getpid())} {
		if !strings.Contains(last, want) {
			t.Fatalf("push path %q has no %q", last, want)
		}
	}
	// "user:pass:word" is split at the first colon.
	req := httptest.NewRequest("GET", "/", nil)
	req.SetBasicAuth("user", "pass:word")
	if auth != req.Header.Get("Authorization") {
		t.Fatalf("Authorization %q", auth)
	}
}
