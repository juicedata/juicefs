//go:build !libjfs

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
	"os"
	"strconv"
	"testing"
)

func TestPushLabels(t *testing.T) {
	labels := pushLabels("vol", "")
	if labels["vol_name"] != "vol" || labels["mp"] != "sdk-"+strconv.Itoa(os.Getpid()) {
		t.Fatalf("labels %v", labels)
	}
	if h, err := os.Hostname(); err == nil && labels["instance"] != h {
		t.Fatalf("instance %q, want %q", labels["instance"], h)
	}

	labels = pushLabels("vol", "env:prod;vol_name:other")
	if labels["env"] != "prod" || labels["vol_name"] != "other" {
		t.Fatalf("labels %v", labels)
	}
}
