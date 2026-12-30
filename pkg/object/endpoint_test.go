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
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewIBMCOSInvalidEndpoint(t *testing.T) {
	cases := []string{
		"http://[::1",
		"https://bad host",
		"https://mybucket",
		"https://mybucket.s3",
		"https://.s3.us-south.cloud-object-storage.appdomain.cloud",
	}
	for _, endpoint := range cases {
		t.Run(endpoint, func(t *testing.T) {
			_, err := newIBMCOS(endpoint, "key", "instance", "")
			require.Error(t, err)
		})
	}
}

func TestNewOBSInvalidEndpoint(t *testing.T) {
	_, err := newOBS("https://mybucket.obs-internal", "ak", "sk", "")
	require.Error(t, err)
}
