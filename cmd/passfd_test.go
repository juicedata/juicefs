//go:build !windows
// +build !windows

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

package cmd

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func resetPassFDGlobals(t *testing.T) {
	t.Helper()
	fuseMu.Lock()
	oldFD := fuseFd
	oldSetting := append([]byte(nil), fuseSetting...)
	oldCSI := csiCommPath
	fuseFd = 0
	fuseSetting = []byte("FUSE")
	csiCommPath = ""
	fuseMu.Unlock()

	t.Cleanup(func() {
		fuseMu.Lock()
		if fuseFd > 0 && fuseFd != oldFD {
			_ = syscall.Close(fuseFd)
		}
		fuseFd = oldFD
		fuseSetting = oldSetting
		csiCommPath = oldCSI
		fuseMu.Unlock()
	})
}

func makeUnixTestDir(t *testing.T) string {
	t.Helper()
	// Keep Unix socket paths short to stay under Darwin's 104-byte sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "jfs-passfd-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestPassFDSocketPermissionsAndSymlinkSafety(t *testing.T) {
	resetPassFDGlobals(t)
	dir := makeUnixTestDir(t)

	// Refuse to remove a pre-existing regular file or symlink at socket path.
	regPath := filepath.Join(dir, "regular")
	require.NoError(t, os.WriteFile(regPath, []byte("keep"), 0o600))
	ln, err := startFuseFDServer(regPath)
	require.Error(t, err)
	require.Nil(t, ln)
	data, err := os.ReadFile(regPath)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))

	linkPath := filepath.Join(dir, "symlink")
	require.NoError(t, os.Symlink(regPath, linkPath))
	ln, err = startFuseFDServer(linkPath)
	require.Error(t, err)
	require.Nil(t, ln)
	_, err = os.Lstat(linkPath)
	require.NoError(t, err)

	// Socket must be 0600 even if process umask is 0.
	sockPath := filepath.Join(dir, "fuse_fd_comm.test")
	oldUmask := syscall.Umask(0)
	ln, err = startFuseFDServer(sockPath)
	syscall.Umask(oldUmask)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	fi, err := os.Lstat(sockPath)
	require.NoError(t, err)
	require.NotZero(t, fi.Mode()&os.ModeSocket)
	require.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	// Same-UID sendFuseFd and getFuseFd round-trip succeeds with FD_CLOEXEC set.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer r.Close()
	defer w.Close()

	require.NoError(t, sendFuseFd(sockPath, []byte("FUSE_SETTING"), int(r.Fd())))
	gotFD, gotMsg := getFuseFd(sockPath)
	require.Greater(t, gotFD, 0)
	defer func() { _ = syscall.Close(gotFD) }()
	require.Equal(t, []byte("FUSE_SETTING"), gotMsg)

	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(gotFD), syscall.F_GETFD, 0)
	require.Zero(t, errno)
	require.NotZero(t, flags&syscall.FD_CLOEXEC)
}

func TestPassFDRejectsMismatchedPeerUID(t *testing.T) {
	resetPassFDGlobals(t)

	// Seed supervisor with an open FD that an untrusted peer must not steal or close.
	seedR, seedW, err := os.Pipe()
	require.NoError(t, err)
	defer seedW.Close()
	seedFD, err := syscall.Dup(int(seedR.Fd()))
	require.NoError(t, err)
	_ = seedR.Close()
	syscall.CloseOnExec(seedFD)

	fuseMu.Lock()
	fuseFd = seedFD
	fuseSetting = []byte("SECRET_INIT")
	fuseMu.Unlock()

	sp, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	require.NoError(t, err)
	srvFile := os.NewFile(uintptr(sp[0]), "srv")
	srvConnRaw, err := net.FileConn(srvFile)
	_ = srvFile.Close()
	require.NoError(t, err)
	srvConn := srvConnRaw.(*net.UnixConn)
	cliFD := sp[1]
	defer func() { _ = syscall.Close(cliFD) }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		handleFDRequestWithUID(srvConn, uint32(os.Geteuid())+1)
	}()

	// Attacker tries to receive the FUSE FD and inject a forged FD.
	msg := make([]byte, 128)
	oob := make([]byte, syscall.CmsgSpace(2*4))
	n, oobn, _, _, _ := syscall.Recvmsg(cliFD, msg, oob, MSG_CMSG_CLOEXEC)
	require.Zero(t, n)
	require.Zero(t, oobn)

	forgedR, forgedW, err := os.Pipe()
	require.NoError(t, err)
	defer forgedR.Close()
	defer forgedW.Close()
	_ = syscall.Sendmsg(cliFD, []byte("FORGED"), syscall.UnixRights(int(forgedR.Fd())), nil, 0)
	<-done

	fuseMu.Lock()
	retained := fuseFd
	retainedSetting := append([]byte(nil), fuseSetting...)
	fuseMu.Unlock()

	require.Equal(t, seedFD, retained, "supervisor fuseFd must remain intact after rejected peer")
	require.Equal(t, []byte("SECRET_INIT"), retainedSetting)

	// Confirm the retained FD is still open and valid.
	_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(retained), syscall.F_GETFD, 0)
	require.Zero(t, errno)
}

func TestPrepareFuseCommPathAndPrivateDir(t *testing.T) {
	resetPassFDGlobals(t)

	// Non-CSI mode creates a 0700 private directory under /tmp.
	oldUmask := syscall.Umask(0)
	runtimeDir, commPath, err := prepareFuseCommPath()
	syscall.Umask(oldUmask)
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(runtimeDir) }()

	require.NotEmpty(t, runtimeDir)
	require.True(t, strings.HasPrefix(filepath.Base(runtimeDir), "juicefs-"))
	require.Equal(t, runtimeDir, filepath.Dir(commPath))
	require.True(t, strings.HasPrefix(filepath.Base(commPath), "fuse_fd_comm."))

	fi, err := os.Lstat(runtimeDir)
	require.NoError(t, err)
	require.True(t, fi.IsDir())
	require.Equal(t, os.FileMode(0o700), fi.Mode().Perm())

	// Permissive directory owned by current user is tightened back to 0700.
	require.NoError(t, os.Chmod(runtimeDir, 0o777))
	require.NoError(t, ensurePrivateDir(runtimeDir))
	fi, err = os.Lstat(runtimeDir)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o700), fi.Mode().Perm())

	// Symlink and regular file are rejected by ensurePrivateDir.
	base := makeUnixTestDir(t)
	reg := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(reg, []byte("x"), 0o600))
	require.Error(t, ensurePrivateDir(reg))

	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(runtimeDir, link))
	require.Error(t, ensurePrivateDir(link))

	// CSI mode keeps /tmp/fuse_fd_comm.<pid> for CSI driver compatibility.
	csiCommPath = "/tmp/fuse_fd_csi_comm.sock"
	csiDir, csiPath, err := prepareFuseCommPath()
	require.NoError(t, err)
	require.Empty(t, csiDir)
	require.Equal(t, "/tmp", filepath.Dir(csiPath))
	require.True(t, strings.HasPrefix(filepath.Base(csiPath), "fuse_fd_comm."))
}

func TestRestoreDaemonUmask(t *testing.T) {
	saved := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(saved) })

	syscall.Umask(0)
	restoreDaemonUmask(0)
	got := syscall.Umask(0)
	require.Equal(t, 0o022, got)

	restoreDaemonUmask(0o077)
	got = syscall.Umask(0)
	require.Equal(t, 0o077, got)
}
