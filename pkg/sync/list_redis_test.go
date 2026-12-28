//go:build !noredis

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

package sync

import (
	"os"
	"reflect"
	"testing"

	"github.com/juicedata/juicefs/pkg/object"
)

func TestSyncKeyRangeRedisLiteralStart(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("requires REDIS_ADDR")
	}
	base, err := object.CreateStorage("redis", addr, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	store := object.WithPrefix(base, t.TempDir()+"/")
	for _, key := range []string{"a[bc]", "ab", `q\*?`} {
		putObjects(t, store, key)
		defer store.Delete(t.Context(), key)
	}
	for _, key := range []string{"a[bc]", `q\*?`} {
		ch, err := listAll(t.Context(), store, "", key, key, false, true, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := collectKeys(t, ch); !reflect.DeepEqual(got, []string{key}) {
			t.Errorf("range [%q, %q] = %q", key, key, got)
		}
	}
}
