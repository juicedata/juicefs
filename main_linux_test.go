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

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/juicedata/juicefs/pkg/utils"
	"github.com/juicedata/juicefs/pkg/vfs"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	if os.Getenv("JFS_TEST_MOUNT_FLUSH") == "1" {
		if os.Getenv("JFS_SUPERVISOR") != "" {
			fmt.Fprintln(os.Stderr, "test: mount worker started")
			gomonkey.ApplyMethodReturn((*vfs.VFS)(nil), "FlushAll", syscall.EIO)
		}
		main()
		return
	}
	os.Exit(m.Run())
}

func TestForegroundMountFlushError(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to unmount FUSE")
	}
	dir := t.TempDir()
	meta := "sqlite3://" + filepath.Join(dir, "meta.db")
	mp := filepath.Join(dir, "mnt")
	t.Setenv("JFS_TEST_MOUNT_FLUSH", "1")
	t.Setenv("JFS_SUPERVISOR", "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	format := exec.CommandContext(ctx, os.Args[0], "format", "--bucket", filepath.Join(dir, "objects"), meta, "test")
	out, err := format.CombinedOutput()
	require.NoError(t, err, "%s", out)

	var log bytes.Buffer
	mount := exec.CommandContext(ctx, os.Args[0], "mount", "--log-level=fatal", "--no-usage-report", "--cache-dir", filepath.Join(dir, "cache"), meta, mp)
	mount.Stdout, mount.Stderr = &log, &log
	mount.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	mount.Cancel = func() error { return syscall.Kill(-mount.Process.Pid, syscall.SIGKILL) }
	require.NoError(t, mount.Start())
	defer func() {
		_ = syscall.Unmount(mp, syscall.MNT_DETACH)
		if mount.ProcessState == nil {
			cancel()
			_ = mount.Wait()
		}
	}()
	require.Eventually(t, func() bool {
		ino, err := utils.GetFileInode(mp)
		return err == nil && ino == 1
	}, 15*time.Second, 50*time.Millisecond)
	var unmountErr error
	require.Eventually(t, func() bool {
		unmountErr = syscall.Unmount(mp, 0)
		return unmountErr != syscall.EBUSY
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, unmountErr)
	err = mount.Wait()
	var exit *exec.ExitError
	require.NoError(t, ctx.Err())
	require.ErrorAs(t, err, &exit, "%s", log.String())
	require.Equal(t, 1, exit.ExitCode(), "%s", log.String())
	require.Contains(t, log.String(), syscall.EIO.Error())
	require.Equal(t, 1, strings.Count(log.String(), "test: mount worker started"), "%s", log.String())
}
