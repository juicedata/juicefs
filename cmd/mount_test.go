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

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/juicedata/juicefs/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/juicedata/juicefs/pkg/meta"
	"github.com/juicedata/juicefs/pkg/object"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/urfave/cli/v2"
)

const testMeta = "redis://127.0.0.1:6379/11"

var testMountPoint = filepath.Join(os.TempDir(), fmt.Sprintf("jfs-unit-test-%d", os.Getpid()))

const testVolume = "test"

// gomonkey may encounter the problem of insufficient permissions under mac, please solve it by viewing this link https://github.com/agiledragon/gomonkey/issues/70
func Test_exposeMetrics(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("gomonkey cannot patch functions on darwin/arm64")
	}
	addr := "redis://127.0.0.1:6379/12"
	client := meta.NewClient(addr, nil)
	format := &meta.Format{
		Name:      "test",
		BlockSize: 4096,
		Capacity:  1 << 30,
		DirStats:  true,
	}
	_ = client.Init(format, true)
	var appCtx *cli.Context
	stringPatches := gomonkey.ApplyMethod(reflect.TypeOf(appCtx), "String", func(_ *cli.Context, arg string) string {
		switch arg {
		case "metrics":
			return "127.0.0.1:9567"
		case "consul":
			return "127.0.0.1:8500"
		case "custom-labels":
			return "key1:value1"
		default:
			return ""
		}
	})
	isSetPatches := gomonkey.ApplyMethod(reflect.TypeOf(appCtx), "IsSet", func(_ *cli.Context, arg string) bool {
		switch arg {
		case "custom-labels":
			return true
		default:
			return false
		}
	})
	defer stringPatches.Reset()
	defer isSetPatches.Reset()
	ResetHttp()
	registerer, registry := wrapRegister(appCtx, "test", "test")
	metricsAddr := exposeMetrics(appCtx, registerer, registry)
	client.InitMetrics(registerer)
	vfs.InitMetrics(registerer)
	u := url.URL{Scheme: "http", Host: metricsAddr, Path: "/metrics"}
	resp, err := http.Get(u.String())
	require.Nil(t, err)
	all, err := io.ReadAll(resp.Body)
	require.Nil(t, err)
	require.NotEmpty(t, all)
	require.Contains(t, string(all), `key1="value1"`)

	pprofURL := url.URL{Scheme: "http", Host: metricsAddr, Path: "/debug/pprof/cmdline"}
	pprofResp, err := http.Get(pprofURL.String())
	require.Nil(t, err)
	pprofBody, err := io.ReadAll(pprofResp.Body)
	require.Nil(t, err)
	_ = pprofResp.Body.Close()
	require.Equal(t, http.StatusNotFound, pprofResp.StatusCode)
	require.NotContains(t, string(pprofBody), os.Args[0])

	require.NotPanics(t, func() {
		registerer2, registry2 := wrapRegister(appCtx, "test", "test2")
		_ = exposeMetrics(appCtx, registerer2, registry2)
	})
}

func ResetHttp() {
	http.DefaultServeMux = http.NewServeMux()
}

func resetTestMeta() *redis.Client { // using Redis
	opt, _ := redis.ParseURL(testMeta)
	rdb := redis.NewClient(opt)
	_ = rdb.FlushDB(context.Background())
	return rdb
}

var mountLock sync.Mutex

func mountTemp(t *testing.T, bucket *string, extraFormatOpts []string, extraMountOpts []string) {
	// wait for last mount exit
	for !mountLock.TryLock() {
		time.Sleep(100 * time.Millisecond)
	}

	_ = resetTestMeta()
	testDir := t.TempDir()
	if bucket != nil {
		*bucket = testDir
	}
	formatArgs := []string{"", "format", "--bucket", testDir, testMeta, testVolume}
	if extraFormatOpts != nil {
		formatArgs = append(formatArgs, extraFormatOpts...)
	}
	if err := Main(formatArgs); err != nil {
		t.Fatalf("format failed: %s", err)
	}

	// must do reset, otherwise will panic
	ResetHttp()

	os.Setenv("JFS_SUPERVISOR", "test")
	mountArgs := []string{"", "mount", "--enable-xattr", testMeta, testMountPoint, "--attr-cache", "0", "--entry-cache", "0", "--dir-entry-cache", "0", "--no-usage-report"}
	if extraMountOpts != nil {
		mountArgs = append(mountArgs, extraMountOpts...)
	}
	go func() {
		defer mountLock.Unlock()
		if err := Main(mountArgs); err != nil {
			t.Errorf("mount failed: %s", err)
		}
	}()
	time.Sleep(3 * time.Second)
	inode, err := utils.GetFileInode(testMountPoint)
	if err != nil {
		t.Fatalf("get file inode failed: %s", err)
	}
	if inode != 1 {
		t.Fatalf("mount failed: inode of %s got %d, expect 1", testMountPoint, inode)
	} else {
		t.Logf("mount %s success", testMountPoint)
	}
}

func umountTemp(t *testing.T) {
	if err := Main([]string{"", "umount", testMountPoint}); err != nil {
		t.Fatalf("umount failed: %s", err)
	}
}

func TestMount(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	if err := os.WriteFile(fmt.Sprintf("%s/f1.txt", testMountPoint), []byte("test"), 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}
}

type mountTestStore struct {
	object.ObjectStorage
	calls []string
}

func (s *mountTestStore) Shutdown() { s.calls = append(s.calls, "shutdown") }

func TestMountShutdown(t *testing.T) {
	const mp = "/test-mount-shutdown"
	hooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	defer logger.ReplaceHooks(hooks)
	hook := logtest.NewLocal(&logger.Logger)
	flushErr, closeErr := errors.New("flush failed"), errors.New("close failed")
	for _, tc := range []struct {
		name               string
		flushErr, closeErr error
		level              logrus.Level
		want               []string
	}{
		{"success", nil, nil, logrus.InfoLevel, []string{"exit successfully"}},
		{"flush", flushErr, nil, logrus.ErrorLevel, []string{"flush failed"}},
		{"close", nil, closeErr, logrus.ErrorLevel, []string{"close failed"}},
		{"both", flushErr, closeErr, logrus.ErrorLevel, []string{"flush failed", "close failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook.Reset()
			store := &mountTestStore{}
			shutdownMount(mp, func(path string) error {
				require.Empty(t, path)
				store.calls = append(store.calls, "flush")
				return tc.flushErr
			}, func() error {
				store.calls = append(store.calls, "close")
				return tc.closeErr
			}, store)
			assert.Equal(t, []string{"flush", "close", "shutdown"}, store.calls)

			var messages []string
			for _, entry := range hook.AllEntries() {
				if strings.Contains(entry.Message, mp) {
					assert.Equal(t, tc.level, entry.Level)
					messages = append(messages, entry.Message)
				}
			}
			require.Len(t, messages, len(tc.want))
			for i, want := range tc.want {
				assert.Contains(t, messages[i], want)
			}
		})
	}
}

func TestFtruncate(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	defer umountTemp(t)

	fpath := fmt.Sprintf("%s/f1.txt", testMountPoint)
	if err := os.WriteFile(fpath, []byte("test"), 0644); err != nil {
		t.Fatalf("write file failed: %s", err)
	}
	file, err := os.OpenFile(fpath, os.O_RDWR, 0644)
	if err != nil {
		t.Fatalf("open file failed: %s", err)
	}
	if err = syscall.Ftruncate(int(file.Fd()), 1024); err != nil {
		t.Fatalf("ftruncate failed: %s", err)
	}
	fileInfo, err := os.Stat(fpath)
	if err != nil {
		t.Fatalf("stat file failed: %s", err)
	}
	if fileInfo.Size() != 1024 {
		t.Fatalf("ftruncate failed: file size is %d, expect 1024", fileInfo.Size())
	}
	if err = os.Remove(fpath); err != nil {
		t.Fatalf("remove file failed: %s", err)
	}
	if _, err = os.Stat(fpath); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("file still exists after delete: %s", err)
	}
	err = syscall.Ftruncate(int(file.Fd()), 2048)
	if err != nil {
		t.Fatalf("ftruncate failed: %s", err)
	}
	file.Close()
	_, err = os.Stat(fpath)
	if !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("file still exists after close: %s", err)
	}
}
func TestUpdateFstab(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.SkipNow()
	}
	mockFstab, err := os.CreateTemp(t.TempDir(), "fstab")
	if err != nil {
		t.Fatalf("cannot make temp file: %s", err)
	}

	patches := gomonkey.ApplyFunc(os.Rename, func(src, dest string) error {
		content, err := os.ReadFile(mockFstab.Name())
		if err != nil {
			t.Fatalf("error reading mocked fstab: %s", err)
		}
		rv := "redis://127.0.0.1:6379/11 /tmp/jfs-unit-test juicefs _netdev,enable-xattr,entry-cache=2,max-uploads=3,max_read=99,no-usage-report,writeback 0 0"
		lv := strings.TrimSpace(string(content))
		if lv != rv {
			t.Fatalf("incorrect fstab entry: %s", content)
		}
		return os.Rename(src, dest)
	})
	defer patches.Reset()
	mountArgs := []string{"juicefs", "mount", "--enable-xattr", testMeta, testMountPoint, "--no-usage-report"}
	mountOpts := []string{"--update-fstab", "--writeback", "--entry-cache=2", "--max-uploads", "3", "-o", "max_read=99"}
	patches = gomonkey.ApplyGlobalVar(&os.Args, append(mountArgs, mountOpts...))
	defer patches.Reset()
	mountTemp(t, nil, nil, mountOpts)
	defer umountTemp(t)
}

func TestUmount(t *testing.T) {
	mountTemp(t, nil, nil, nil)
	umountTemp(t)

	inode, err := utils.GetFileInode(testMountPoint)
	if err != nil {
		t.Fatalf("get file inode failed: %s", err)
	}
	if inode == 1 {
		t.Fatalf("umount failed: inode of %s is 1", testMountPoint)
	}
}

func tryMountTemp(t *testing.T, bucket *string, extraFormatOpts []string, extraMountOpts []string) error {
	// wait for last mount exit
	for !mountLock.TryLock() {
		time.Sleep(100 * time.Millisecond)
	}

	_ = resetTestMeta()
	testDir := t.TempDir()
	if bucket != nil {
		*bucket = testDir
	}
	formatArgs := []string{"", "format", "--bucket", testDir, testMeta, testVolume}
	if extraFormatOpts != nil {
		formatArgs = append(formatArgs, extraFormatOpts...)
	}
	if err := Main(formatArgs); err != nil {
		return fmt.Errorf("format failed: %w", err)
	}

	// must do reset, otherwise will panic
	ResetHttp()

	mountArgs := []string{"", "mount", "--enable-xattr", testMeta, testMountPoint, "--attr-cache", "0", "--entry-cache", "0", "--dir-entry-cache", "0", "--no-usage-report"}
	if extraMountOpts != nil {
		mountArgs = append(mountArgs, extraMountOpts...)
	}

	os.Setenv("JFS_SUPERVISOR", "test")
	errChan := make(chan error, 1)
	go func() {
		defer mountLock.Unlock()
		errChan <- Main(mountArgs)
	}()

	select {
	case err := <-errChan:
		if err != nil {
			return fmt.Errorf("mount failed: %w", err)
		}
	case <-time.After(3 * time.Second):
	}

	inode, err := utils.GetFileInode(testMountPoint)
	if err != nil {
		return fmt.Errorf("get file inode failed: %w", err)
	}
	if inode != 1 {
		return fmt.Errorf("mount failed: inode of %s is %d, expect 1", testMountPoint, inode)
	}
	t.Logf("mount %s success", testMountPoint)
	return nil
}

func TestMountVersionMatch(t *testing.T) {
	oriVersion := version.Version()
	version.SetVersion("1.1.0")
	defer version.SetVersion(oriVersion)

	err := tryMountTemp(t, nil, nil, nil)
	assert.Nil(t, err)
	umountTemp(t)

	err = tryMountTemp(t, nil, []string{"--enable-acl=true"}, nil)
	assert.Contains(t, err.Error(), "check version")
}

func TestParseUIDGID(t *testing.T) {
	tests := []struct {
		input       string
		defaultUid  uint32
		defaultGid  uint32
		expectedUid uint32
		expectedGid uint32
	}{
		{"1000:1000", 65534, 65534, 1000, 1000},
		{"1000:", 65534, 65534, 1000, 65534},
		{":1000", 65534, 65534, 65534, 1000},
		{"", 65534, 65534, 65534, 65534},
		{"0:1000", 65534, 65534, 65534, 1000},
		{"1000:0", 65534, 65534, 1000, 65534},
	}

	for _, tt := range tests {
		uid, gid := parseUIDGID(tt.input, tt.defaultUid, tt.defaultGid)
		if uid != tt.expectedUid || gid != tt.expectedGid {
			t.Errorf("parseUIDGID(%q) = (%d, %d), want (%d, %d)", tt.input, uid, gid, tt.expectedUid, tt.expectedGid)
		}
	}
}

func TestCompressLevelFlag(t *testing.T) {
	hooks := logger.ReplaceHooks(make(logrus.LevelHooks))
	defer logger.ReplaceHooks(hooks)
	hook := logtest.NewLocal(&logger.Logger)

	run := func(format *meta.Format, args ...string) (int, error) {
		var level int
		app := &cli.App{
			Flags: clientFlags(1.0),
			Action: func(c *cli.Context) error {
				level = getChunkConf(c, format).CompressLevel
				return nil
			},
		}
		err := app.Run(append([]string{"juicefs"}, args...))
		return level, err
	}

	zstdFmt := &meta.Format{Name: "vol", BlockSize: 4096, Compression: "zstd"}
	for _, tc := range []struct {
		name     string
		format   *meta.Format
		args     []string
		want     int
		wantWarn bool
	}{
		{"default", zstdFmt, nil, 1, false},
		{"zstd", zstdFmt, []string{"--compress-level", "6"}, 6, false},
		{"non-zstd", &meta.Format{Name: "vol", BlockSize: 4096, Compression: "lz4"}, []string{"--compress-level", "6"}, 6, true},
		{"unloaded-format", &meta.Format{BlockSize: 4096}, []string{"--compress-level", "6"}, 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook.Reset()
			level, err := run(tc.format, tc.args...)
			require.NoError(t, err)
			assert.Equal(t, tc.want, level)
			if tc.wantWarn {
				require.NotEmpty(t, hook.AllEntries())
				assert.Contains(t, hook.LastEntry().Message, "compress-level is only supported for zstd")
			} else {
				assert.Empty(t, hook.AllEntries())
			}
		})
	}

	for _, bad := range []string{"0", "-1", "23"} {
		_, err := run(zstdFmt, "--compress-level", bad)
		require.ErrorContains(t, err, "compress-level must be between 1 and 22")
	}
}
