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
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSplitBucketPrefix(t *testing.T) {
	cases := []struct{ storage, in, bucket, prefix string }{
		{"s3", "http://minio:9000/mybucket/team-a/vol1", "http://minio:9000/mybucket", "team-a/vol1"},
		{"s3", "HTTP://minio:9000/mybucket/team-a/vol1", "HTTP://minio:9000/mybucket", "team-a/vol1"},
		{"s3", "http://minio:9000/mybucket/team-a/vol1/", "http://minio:9000/mybucket", "team-a/vol1"},
		{"s3", "http://minio:9000/mybucket//team-a/vol1", "http://minio:9000/mybucket", "team-a/vol1"},
		{"s3", "http://minio:9000/mybucket-%d/team-a/vol1", "http://minio:9000/mybucket-%d", "team-a/vol1"},
		{"S3", "https://s3.example.com/mybucket/a/b", "https://s3.example.com/mybucket", "a/b"},
		{"s3", "https://s3.example.com/mybucket/team%20a/vol1", "https://s3.example.com/mybucket", "team a/vol1"},
		{"s3", "https://s3.us-east-1.amazonaws.com/mybucket/a/b?disable-checksum=true", "https://s3.us-east-1.amazonaws.com/mybucket?disable-checksum=true", "a/b"},
		{"s3", "http://minio:9000/mybucket", "http://minio:9000/mybucket", ""},
		{"s3", "http://minio:9000/mybucket/", "http://minio:9000/mybucket/", ""},
		{"s3", "http://minio:9000/mybucket///", "http://minio:9000/mybucket///", ""},
		{"s3", "http://minio:9000//mybucket/a", "http://minio:9000//mybucket/a", ""},
		{"s3", "https://mybucket.s3.us-east-1.amazonaws.com", "https://mybucket.s3.us-east-1.amazonaws.com", ""},
		{"s3", "https://mybucket.s3.us-east-1.amazonaws.com/", "https://mybucket.s3.us-east-1.amazonaws.com/", ""},
		{"s3", "s3://minio:9000/mybucket/a", "s3://minio:9000/mybucket/a", ""},
		{"s3", "mybucket.s3.amazonaws.com?x=http://a/b/c", "mybucket.s3.amazonaws.com?x=http://a/b/c", ""},
		{"s3", "minio:9000/mybucket/a", "minio:9000/mybucket/a", ""},
		{"file", "file:///var/jfs/a/b", "file:///var/jfs/a/b", ""},
		{"minio", "http://minio:9000/mybucket/a", "http://minio:9000/mybucket/a", ""},
	}
	for _, c := range cases {
		bucket, prefix := SplitBucketPrefix(c.storage, c.in)
		if bucket != c.bucket || prefix != c.prefix {
			t.Errorf("SplitBucketPrefix(%q, %q) = (%q, %q), want (%q, %q)", c.storage, c.in, bucket, prefix, c.bucket, c.prefix)
		}
	}
}

func TestBucketPrefixKeys(t *testing.T) {
	_, prefix := SplitBucketPrefix("s3", "http://minio:9000/mybucket/team-a/vol1")
	mem, err := newMem("mybucket", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	s := WithPrefix(mem, prefix+"/")
	if err := s.Put(context.Background(), "chunks/0/0/1_0_4", bytes.NewReader([]byte("x"))); err != nil {
		t.Fatal(err)
	}
	inner := mem.(*memStore)
	if _, ok := inner.objects["team-a/vol1/chunks/0/0/1_0_4"]; !ok || len(inner.objects) != 1 {
		t.Fatalf("unexpected objects: %v", inner.objects)
	}
}

func TestCreateVolumeStorageBucketPrefix(t *testing.T) {
	if !IsSupported("s3") {
		t.Skip("s3 storage disabled")
	}
	t.Setenv("JFS_S3_VHOST_STYLE", "")
	gotPath := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath <- r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tests := []struct {
		name      string
		bucket    string
		shards    int
		wantPaths []string
	}{
		{"with prefix", srv.URL + "/mybucket/team-a/vol1", 0, []string{"/mybucket/team-a/vol1/chunks/0/0/1_0_4"}},
		{"with prefix and query", srv.URL + "/mybucket/team-a/vol1?disable-checksum=true", 0, []string{"/mybucket/team-a/vol1/chunks/0/0/1_0_4"}},
		{"sharded with prefix", srv.URL + "/mybucket-%d/team-a/vol1", 2, []string{"/mybucket-0/team-a/vol1/chunks/0/0/1_0_4", "/mybucket-1/team-a/vol1/chunks/0/0/1_0_4"}},
		{"without prefix", srv.URL + "/mybucket", 0, []string{"/mybucket/myjfs/chunks/0/0/1_0_4"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			blob, err := CreateVolumeStorage(VolumeConfig{
				Name:      "myjfs",
				Storage:   "s3",
				Bucket:    tc.bucket,
				AccessKey: "ak",
				SecretKey: "sk",
				Shards:    tc.shards,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := blob.Put(context.Background(), "chunks/0/0/1_0_4", bytes.NewReader([]byte("x"))); err != nil {
				t.Fatal(err)
			}
			path := <-gotPath
			matched := false
			for _, want := range tc.wantPaths {
				if path == want {
					matched = true
					break
				}
			}
			if !matched {
				t.Fatalf("PUT path = %q, want one of %q", path, tc.wantPaths)
			}
		})
	}
}
