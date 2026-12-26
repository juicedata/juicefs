//go:build !nogs
// +build !nogs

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
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func newTestGS(t *testing.T, handler http.HandlerFunc) *gs {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	cli, err := storage.NewClient(
		context.Background(),
		option.WithEndpoint(srv.URL+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(srv.Client()),
	)
	if err != nil {
		t.Fatalf("new storage client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return &gs{clients: []*storage.Client{cli}, bucket: "test-bucket", region: "us-central1"}
}

func TestGSCreateExisting(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_PROJECT", "test-project")

	t.Run("empty-bucket", func(t *testing.T) {
		var createCalls atomic.Int32
		g := newTestGS(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/b/test-bucket/o") {
				_, _ = w.Write([]byte(`{"kind":"storage#objects"}`))
				return
			}
			if r.Method == http.MethodPost {
				createCalls.Add(1)
			}
			w.WriteHeader(http.StatusBadRequest)
		})
		if err := g.Create(context.Background()); err != nil {
			t.Fatalf("Create on existing empty bucket: %v", err)
		}
		if createCalls.Load() != 0 {
			t.Fatalf("expected no bucket create call, got %d", createCalls.Load())
		}
	})

	for _, tc := range []struct {
		name    string
		msg     string
		wantErr bool
	}{
		{"already-owned-409", "Your previous request to create the named bucket succeeded and you already own it.", false},
		{"legacy-owned-409", "You already own this bucket", false},
		{"other-owner-409", "Sorry, that name is not available. Please try a different one.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGS(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":409,"message":"` + tc.msg + `"}}`))
			})
			if err := g.Create(context.Background()); (err != nil) != tc.wantErr {
				t.Fatalf("Create(%s): got err=%v, wantErr=%v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestGSGetNotExist(t *testing.T) {
	origMin, origMax := retryMinBackoff, retryMaxBackoff
	retryMinBackoff, retryMaxBackoff = time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { retryMinBackoff, retryMaxBackoff = origMin, origMax })

	var calls atomic.Int32
	g := newTestGS(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := WithRetry(g).Get(context.Background(), "missing", 0, -1)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get missing: got %v, want os.ErrNotExist", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("WithRetry(gs).Get missing made %d requests, want 1", calls.Load())
	}
}

func TestGSListStartOffset(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var emptyPageCalls, stuckCalls atomic.Int32
	g := newTestGS(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		switch {
		case q.Get("delimiter") == "/" && q.Get("startOffset") == "dir/":
			_, _ = w.Write([]byte(`{"items":[{"name":"dir/","size":"0"},{"name":"p","size":"1"}],"prefixes":["dir/","e/"]}`))
		case q.Get("pageToken") == "tok2":
			_, _ = w.Write([]byte(`{"items":[{"name":"p1","size":"1"}],"nextPageToken":"tok3"}`))
		case q.Get("pageToken") == "stuck":
			if stuckCalls.Add(1) > 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"name":"p","size":"1"}],"nextPageToken":"stuck"}`))
		case q.Get("prefix") == "p" && q.Get("startOffset") == "p" && q.Get("pageToken") == "":
			if emptyPageCalls.Add(1) > 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"items":[{"name":"p","size":"1"}],"nextPageToken":"tok2"}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	objs, more, _, err := g.List(ctx, "", "dir/", "", "/", 10, true)
	if err != nil {
		t.Fatalf("List delimiter: %v", err)
	}
	if len(objs) != 2 || objs[0].Key() != "e/" || !objs[0].IsDir() || objs[1].Key() != "p" || objs[1].IsDir() || more {
		t.Fatalf("List delimiter: got %+v more=%v, want [e/ p] more=false", objs, more)
	}

	objs, more, nextToken, err := g.List(ctx, "p", "p", "", "", 1, true)
	if err != nil {
		t.Fatalf("List limit=1: %v", err)
	}
	if len(objs) != 1 || objs[0].Key() != "p1" || !more || nextToken != "tok3" {
		t.Fatalf("List limit=1: got %+v more=%v nextToken=%q, want [p1] more=true nextToken=tok3", objs, more, nextToken)
	}

	objs, more, nextToken, err = g.List(ctx, "p", "p", "stuck", "", 1, true)
	if err != nil {
		t.Fatalf("List stuck token: %v", err)
	}
	if len(objs) != 0 || !more || nextToken != "stuck" {
		t.Fatalf("List stuck token: got %+v more=%v nextToken=%q, want [] more=true nextToken=stuck", objs, more, nextToken)
	}
}
