//go:build security

package sync

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/securitytest"
)

var syncKnownIssues []securitytest.KnownIssue

// FuzzSyncFilterRules fuzzes --include/--exclude glob parsing and path matching
// (including **, *, ?, character classes, and malformed brackets) on arbitrary keys.
func FuzzSyncFilterRules(f *testing.F) {
	f.Add("--include", "*.txt", "--exclude", "secret/**", "dir/a.txt")
	f.Add("--exclude", "**/*[a-z]*/**", "--include", "*", "a/b/c/d/e.log")
	f.Add("--include", "[unclosed", "--exclude", "\\", "../outside/key")
	f.Add("--include", "/**/", "--exclude", "", "")

	f.Fuzz(func(t *testing.T, flag1, pat1, flag2, pat2, key string) {
		if len(pat1) > 256 || len(pat2) > 256 || len(key) > 512 {
			return
		}
		if flag1 != "--include" && flag1 != "--exclude" {
			flag1 = "--include"
		}
		if flag2 != "--include" && flag2 != "--exclude" {
			flag2 = "--exclude"
		}
		if strings.Count(pat1, "**") > 4 || strings.Count(pat2, "**") > 4 {
			return
		}

		securitytest.Run(t, syncKnownIssues, func() {
			rules := parseIncludeRules([]string{flag1, pat1, flag2, pat2})
			r1 := matchFullPath(rules, key)
			r2 := matchFullPath(rules, key)
			if r1 != r2 {
				securitytest.Violatef("non-deterministic matchFullPath on key %q", key)
			}
			_ = matchLeveledPath(rules, key)
		})
	})
}

// FuzzCheckpointRoundTripAndCorruptLoad fuzzes CheckpointManager Save/Load
// round-tripping across arbitrary prefixes and object keys, as well as loading
// corrupted top-level checkpoint JSON streams.
func FuzzCheckpointRoundTripAndCorruptLoad(f *testing.F) {
	f.Add("dir/", "dir/file.bin", int64(1024), []byte(`{"version":1,"prefix_states":{}}`))
	f.Add("", "a\x00b/\"quote\"\\slash", int64(0), []byte(`not-json`))
	f.Add("sub/nested/", "sub/nested/k", int64(4096), []byte(`{}`))

	f.Fuzz(func(t *testing.T, prefix, key string, size int64, corrupt []byte) {
		if len(prefix) > 256 || len(key) > 512 || len(corrupt) > 64<<10 {
			return
		}
		if size < 0 {
			size = 0
		}

		securitytest.Run(t, syncKnownIssues, func() {
			src, err := object.CreateStorage("mem", "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			dst, err := object.CreateStorage("mem", "", "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			cfg := &Config{}
			mgr := NewCheckpointManager(src, dst, cfg)

			// 1. Round-trip Save -> Load with arbitrary prefix/key strings.
			if key != "" {
				if err := src.Put(context.Background(), key, bytes.NewReader([]byte("x"))); err == nil {
					if obj, herr := src.Head(context.Background(), key); herr == nil {
						mgr.AddPendingKey(prefix, obj)
						mgr.UpdateLastListedKey(prefix, obj)
					}
				}
			}
			_ = mgr.GetOrCreatePrefixState(prefix)
			if err := mgr.Save(mgr.checkpoint); err != nil {
				securitytest.Violatef("CheckpointManager.Save failed: %v", err)
			}
			loaded, err := mgr.Load()
			if err != nil || loaded == nil {
				securitytest.Violatef("CheckpointManager.Load after Save failed: %v", err)
			}

			// 2. Multipart upload checkpoint state matching.
			store := newMultipartUploadStore(nil)
			now := time.Unix(1700000000, 0)
			st := store.EnsureMultipartUploadState(key, size, now, 4<<20, &object.MultipartUpload{UploadID: "u1", MinPartSize: 4 << 20, MaxCount: 10000})
			if !st.isMatched(size, now) {
				securitytest.Violatef("multipartUploadState did not match original size/mtime")
			}

			// 3. Loading arbitrary top-level corrupt checkpoint JSON (without inner
			// PrefixState entries) must reject invalid JSON without panicking.
			if !bytes.Contains(corrupt, []byte("pending_keys")) && !bytes.Contains(corrupt, []byte("failed_keys")) {
				_ = dst.Put(context.Background(), mgr.checkpointKey, bytes.NewReader(corrupt))
				_, _ = mgr.Load()
			}
		})
	})
}
