/*
 * JuiceFS, Copyright 2021 Juicedata, Inc.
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

package utils

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

// mutate_test_job_number: 2
// checksum 9cb13bb28aa7918edaf4f0f4ca92eea5
// checksum 05debda2840d31bac0ab5c20c5510591
func TestMin(t *testing.T) {
	assertEqual(t, min(1, 2), 1)
	assertEqual(t, min(-1, -2), -2)
	assertEqual(t, min(0, 0), 0)
}

func TestExists(t *testing.T) {
	assertEqual(t, Exists("/"), true)
	assertEqual(t, Exists("/not_exist_path"), false)
}

func TestSplitDir(t *testing.T) {
	assertEqual(t, SplitDir("/a:/b"), []string{"/a", "/b"})
	assertEqual(t, SplitDir("a,/b"), []string{"a", "/b"})
	assertEqual(t, SplitDir("/a;b"), []string{"/a;b"})
	assertEqual(t, SplitDir("a/b"), []string{"a/b"})
}

func TestGetInode(t *testing.T) {
	_, err := GetFileInode("")
	if err == nil {
		t.Fatalf("invalid path should fail")
	}
	ino, err := GetFileInode("/")
	if err != nil {
		t.Fatalf("get file inode: %s", err)
	} else if ino > 2 {
		t.Fatalf("inode of root should be 1/2, but got %d", ino)
	}
}

func TestLocalIp(t *testing.T) {
	_, err := GetLocalIp("127.0.0.1")
	if err == nil {
		t.Fatalf("should fail with invalid address")
	}
	ip, err := GetLocalIp("127.0.0.1:22")
	if err != nil {
		t.Fatalf("get local ip: %s", err)
	}
	if ip != "127.0.0.1" {
		t.Fatalf("local ip should be 127.0.0.1, bug got %s", ip)
	}
}

func TestFindLocalIPs(t *testing.T) {
	// Test without interface filter (should return all IPs)
	ips, err := FindLocalIPs()
	if err != nil {
		t.Fatalf("FindLocalIPs failed: %s", err)
	}
	if len(ips) == 0 {
		t.Logf("Warning: No network interfaces found (this might be expected in some environments)")
	}

	// Test with non-existent interface filter (should return no IPs)
	ips, err = FindLocalIPs("nonexistent_interface_12345")
	if err != nil {
		t.Fatalf("FindLocalIPs with filter failed: %s", err)
	}
	if len(ips) != 0 {
		t.Fatalf("Expected 0 IPs with non-existent interface, got %d", len(ips))
	}

	// Test with multiple interface filters
	ips, err = FindLocalIPs("eth0", "en0", "lo0")
	if err != nil {
		t.Fatalf("FindLocalIPs with multiple filters failed: %s", err)
	}
	// We don't assert length here since it depends on the system
	t.Logf("Found %d IPs with eth0/en0/lo0 filter", len(ips))
}

func TestTimeout(t *testing.T) {
	err := WithTimeout(context.TODO(), func(context.Context) error {
		return nil
	}, time.Millisecond*10)
	if err != nil {
		t.Fatalf("fast function should return nil")
	}
	err = WithTimeout(context.TODO(), func(context.Context) error {
		time.Sleep(time.Millisecond * 100)
		return nil
	}, time.Millisecond*10)
	if err == nil || !strings.HasPrefix(err.Error(), "timeout after") {
		t.Fatalf("slow function should  be timeout: %s", err)
	}
}

func TestWithTimeoutCancelResultRace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	callbackReturning := make(chan struct{})

	result := make(chan error, 1)
	go func() {
		result <- WithTimeout(ctx, func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			<-release
			// Let the cancellation branch return before publishing the callback result.
			time.Sleep(10 * time.Millisecond)
			close(callbackReturning)
			return nil
		}, time.Second)
	}()

	<-started
	cancel()
	close(release)
	err := <-result
	if err != context.Canceled {
		t.Fatalf("canceled context should be returned: %s", err)
	}

	<-callbackReturning
	// Give the callback goroutine time to publish its late result to the race detector.
	time.Sleep(time.Millisecond)
}

func TestRemovePassword(t *testing.T) {
	testCase := []struct {
		uri      string
		expected string
	}{
		{"redis://:password@localhost:6379/0",
			"redis://:****@localhost:6379/0",
		},
		{"redis://:pass@word@localhost:6379/0",
			"redis://:****@localhost:6379/0",
		},
		{":password@localhost:6379/0",
			":****@localhost:6379/0",
		},
		{"oss://ak:sk@zhijian-test2.oss-cn-hangzhou.aliyuncs.com",
			"oss://ak:****@zhijian-test2.oss-cn-hangzhou.aliyuncs.com",
		},
		{"/tmp/file",
			"/tmp/file",
		},
		{"file:///tmp/file",
			"file:///tmp/file",
		},
		{"sftp:///tmp/file",
			"sftp:///tmp/file",
		},
	}
	for _, tc := range testCase {
		assertEqual(t, RemovePassword(tc.uri), tc.expected)
	}
}

func TestLookupUserGroupBounds(t *testing.T) {
	maxValid := uint64(math.MaxUint32)
	wantHighOK := maxValid <= math.MaxInt

	parseCases := []struct {
		input  string
		wantID int
		wantOK bool
	}{
		{"0", 0, true},
		{"1000", 1000, true},
		{"2147483647", math.MaxInt32, true},
		{"4294967294", func() int {
			if wantHighOK {
				return int(maxValid - 1)
			}
			return -1
		}(), wantHighOK},
		{"4294967295", func() int {
			if wantHighOK {
				return int(maxValid)
			}
			return -1
		}(), wantHighOK},
		{"4294967296", -1, false},
		{"99999999999999999999", -1, false},
		{"-1", -1, false},
		{"-2", -1, false},
		{"-4294967296", -1, false},
		{"", -1, false},
		{"S-1-5-21-1234", -1, false},
		{"notanumber", -1, false},
	}
	for _, tc := range parseCases {
		gotID, gotOK := parseID(tc.input)
		if gotID != tc.wantID || gotOK != tc.wantOK {
			t.Fatalf("parseID(%q) = (%d, %v), want (%d, %v)", tc.input, gotID, gotOK, tc.wantID, tc.wantOK)
		}
	}

	keys := []string{"123456", "4294967296", "-2", "-4294967296", "nonexistent_jfs_test_id"}
	t.Cleanup(func() {
		mutex.Lock()
		defer mutex.Unlock()
		for _, k := range keys {
			delete(users, k)
			delete(groups, k)
		}
	})

	lookupCases := []struct {
		name string
		want int
	}{
		{"123456", 123456},
		{"4294967296", -1},
		{"-2", -1},
		{"-4294967296", -1},
		{"nonexistent_jfs_test_id", -1},
	}
	for _, tc := range lookupCases {
		if got := LookupUser(tc.name); got != tc.want {
			t.Fatalf("LookupUser(%q) = %d, want %d", tc.name, got, tc.want)
		}
		if got := LookupGroup(tc.name); got != tc.want {
			t.Fatalf("LookupGroup(%q) = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestDuration(t *testing.T) {
	cases := []struct {
		input string
		want  time.Duration
	}{
		{"", 0},
		{"60", time.Minute},
		{"0.5", 500 * time.Millisecond},
		{"0.0000006", 600 * time.Nanosecond},
		{"-0.0000006", -600 * time.Nanosecond},
		{"2h", 2 * time.Hour},
		{"1d", 24 * time.Hour},
		{"1.5d", 36 * time.Hour},
		{"0.1d", 2*time.Hour + 24*time.Minute},
		{"0.01d", 14*time.Minute + 24*time.Second},
		{"1.1d", 26*time.Hour + 24*time.Minute},
		{"0.1d30m", 2*time.Hour + 54*time.Minute},
		{"1d2h", 26 * time.Hour},
		{"invalid", 0},
		{"d", 0},
		{"NaN", 0},
		{"Inf", 0},
		{"-Inf", 0},
		{"NaNd", 0},
		{"Infd", 0},
		{"1e30", 0},
		{"-1e30", 0},
		{"1e400", 0},
		{"1e30d", 0},
		{"-1e30d", 0},
		{"106752d", 0},
		{"-106752d", 0},
		{"106751d24h", 0},
		{"-106751d-24h", 0},
		{"9223372036.854775807", 0},
		{"-9223372036.854776", math.MinInt64},
	}
	for _, tc := range cases {
		if got := Duration(tc.input); got != tc.want {
			t.Errorf("Duration(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}
