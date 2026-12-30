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

package main

import (
	"encoding/json"
	"testing"
)

func TestInitFileSystemInvalidConfig(t *testing.T) {
	h := initFileSystem(0, 0, t.Name(), "{", "user", "group", "root", "root")
	if h != 0 {
		t.Fatalf("invalid config returned handle %d, want 0", h)
	}
}

func TestInitFileSystemMetadataError(t *testing.T) {
	name := t.Name()
	conf := javaConf{MetaURL: "unsupported://localhost/db", CacheDir: t.TempDir()}
	data, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	if h := initFileSystem(0, 0, name, string(data), "user", "group", "root", "root"); h != 0 {
		t.Fatalf("metadata error returned handle %d, want 0", h)
	}

	fslock.Lock()
	_, exists := activefs[fsKey{name: name, conf: cleanConf(conf)}]
	fslock.Unlock()
	if exists {
		t.Fatal("failed initialization left an active filesystem")
	}
}
