/*
 * JuiceFS, Copyright 2022 Juicedata, Inc.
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

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDebug(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	require.NotNil(t, Main([]string{"", "debug", "/jfs/test/mp"}), "mount point does not exist")
	require.NotNil(t, Main([]string{"", "debug", "./"}), "directory is not a mount point")
	require.NotNil(t, Main([]string{"", "debug", "--out-dir", "./debug_test.go", testMountPoint}), "specify a file as out dir")

	cases := []struct {
		arg string
		val string
	}{
		{"--log /var/log/jfs.log", "/var/log/jfs.log"},
		{"--log=/var/log/jfs.log", "/var/log/jfs.log"},
		{"--log   =   /var/log/jfs.log", "/var/log/jfs.log"},
		{"--log=    /var/log/jfs.log", "/var/log/jfs.log"},
		{"--log    =/var/log/jfs.log", "/var/log/jfs.log"},
		{"--log      /var/log/jfs.log", "/var/log/jfs.log"},
	}
	for i, c := range cases {
		require.True(t, logArg.FindStringSubmatch(c.arg)[2] == c.val, fmt.Sprintf("valid log arg %d", i))
	}
}

func TestParsePortFromAddr(t *testing.T) {
	cases := []struct {
		name    string
		addr    string
		want    int
		wantErr bool
	}{
		{name: "ipv4", addr: "127.0.0.1:6060", want: 6060},
		{name: "wildcard host", addr: "*:6060", want: 6060},
		{name: "empty host", addr: ":6060", want: 6060},
		{name: "ipv6 loopback", addr: "[::1]:6060", want: 6060},
		{name: "ipv6 unspecified", addr: "[::]:6060", want: 6060},
		{name: "ipv6 full", addr: "[fe80::1]:6065", want: 6065},
		{name: "empty", addr: "", wantErr: true},
		{name: "missing host separator", addr: "6060", wantErr: true},
		{name: "non-numeric port", addr: "[::1]:abc", wantErr: true},
		{name: "zero port", addr: "[::1]:0", wantErr: true},
		{name: "out-of-range port", addr: "[::1]:70000", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parsePortFromAddr(tc.addr)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestGetPprofPortFromConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := `{"Port":{"DebugAgent":"[::1]:6065"}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".config"), []byte(cfg), 0600))

	port, err := getPprofPort("0", dir, false)
	require.NoError(t, err)
	require.Equal(t, 6065, port)
}
