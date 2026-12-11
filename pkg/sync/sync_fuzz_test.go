//go:build security

package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/securitytest"
)

var syncKnownIssues = []securitytest.KnownIssue{
	// object.UnmarshalObject uses unchecked type assertions, so a malformed
	// pending_keys/failed_keys entry in a checkpoint panics on Load.
	{Issue: "https://github.com/juicedata/juicefs/issues/7988", Match: []string{"interface conversion", "object.UnmarshalObject"}},
}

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

func normalizeJSONString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal(%q): %v", s, err)
	}
	var out string
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return out
}

// FuzzCheckpointRoundTripAndCorruptLoad fuzzes CheckpointManager Save/Load
// round-tripping across arbitrary prefixes and object keys, as well as loading
// corrupted checkpoint JSON streams (including malformed nested entries).
func FuzzCheckpointRoundTripAndCorruptLoad(f *testing.F) {
	f.Add("dir/", "dir/file.bin", int64(1024), []byte(`{"prefix_state":{}}`))
	f.Add("", "a\x00b/\"quote\"\\slash", int64(0), []byte(`not-json`))
	f.Add("sub/nested/", "sub/nested/k", int64(4096), []byte(`{"prefix_state":{"p":{"pending_keys":{"k":{}}}}}`))
	f.Add("p/", "p/obj", int64(128), []byte(`{"prefix_state":{"p":{"failed_keys":{"k":{"mtime":123,"key":"k"}}}}}`))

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
			var savedObj object.Object
			if key != "" {
				if err := src.Put(context.Background(), key, bytes.NewReader([]byte("x"))); err == nil {
					if obj, herr := src.Head(context.Background(), key); herr == nil {
						mgr.AddPendingKey(prefix, obj)
						mgr.UpdateLastListedKey(prefix, obj)
						savedObj = obj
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
			normPrefix := normalizeJSONString(t, prefix)
			ps, ok := loaded.PrefixState[normPrefix]
			if !ok || ps == nil {
				securitytest.Violatef("loaded checkpoint missing prefix %q (normalized %q)", prefix, normPrefix)
			}
			if savedObj != nil {
				normKey := normalizeJSONString(t, savedObj.Key())
				if ps.LastListedKey != normKey {
					securitytest.Violatef("loaded LastListedKey = %q, want %q", ps.LastListedKey, normKey)
				}
				restoredObj, ok := ps.PendingKeys[normKey]
				if !ok || restoredObj == nil {
					securitytest.Violatef("loaded PendingKeys missing key %q", normKey)
				} else if restoredObj.Size() != savedObj.Size() {
					securitytest.Violatef("loaded pending object size = %d, want %d", restoredObj.Size(), savedObj.Size())
				}
			}

			// 2. Multipart upload checkpoint state matching.
			store := newMultipartUploadStore(nil)
			now := time.Unix(1700000000, 0)
			st := store.EnsureMultipartUploadState(key, size, now, 4<<20, &object.MultipartUpload{UploadID: "u1", MinPartSize: 4 << 20, MaxCount: 10000})
			if !st.isMatched(size, now) {
				securitytest.Violatef("multipartUploadState did not match original size/mtime")
			}

			// 3. Loading arbitrary corrupt checkpoint JSON (including malformed
			// nested pending_keys / failed_keys entries) must never panic.
			_ = dst.Put(context.Background(), mgr.checkpointKey, bytes.NewReader(corrupt))
			_, _ = mgr.Load()
		})
	})
}
