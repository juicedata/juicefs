//go:build security && !windows

package cmd

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/juicedata/juicefs/pkg/securitytest"
)

var passfdKnownIssues []securitytest.KnownIssue

func saveAndResetPassFDGlobals(tb testing.TB) {
	tb.Helper()
	fuseMu.Lock()
	oldFD := fuseFd
	oldSetting := append([]byte(nil), fuseSetting...)
	oldCSI := csiCommPath
	fuseFd = 0
	fuseSetting = []byte("FUSE")
	csiCommPath = ""
	fuseMu.Unlock()

	tb.Cleanup(func() {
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

func recordLinuxFDTarget(tracked map[string]struct{}, fd int) {
	if runtime.GOOS != "linux" || fd < 0 {
		return
	}
	if link, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd)); err == nil && link != "" {
		tracked[link] = struct{}{}
	}
}

func leakedLinuxFDTargets(tb testing.TB, tracked map[string]struct{}) []string {
	tb.Helper()
	if runtime.GOOS != "linux" || len(tracked) == 0 {
		return nil
	}
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		tb.Fatalf("read /proc/self/fd: %v", err)
	}
	var leaked []string
	for _, e := range entries {
		link, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		if _, ok := tracked[link]; ok {
			leaked = append(leaked, e.Name()+"->"+link)
		}
	}
	return leaked
}

func makeUnixConnPair(tb testing.TB, tracked map[string]struct{}) (*net.UnixConn, int) {
	tb.Helper()
	sp, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		tb.Fatalf("socketpair: %v", err)
	}
	if tracked != nil {
		recordLinuxFDTarget(tracked, sp[0])
		recordLinuxFDTarget(tracked, sp[1])
	}
	f := os.NewFile(uintptr(sp[0]), "passfd-srv")
	c, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		_ = syscall.Close(sp[1])
		tb.Fatalf("fileconn: %v", err)
	}
	uc, ok := c.(*net.UnixConn)
	if !ok {
		_ = c.Close()
		_ = syscall.Close(sp[1])
		tb.Fatalf("expected *net.UnixConn, got %T", c)
	}
	return uc, sp[1]
}

// FuzzPassFDHandleRequest fuzzes the supervisor passfd exchange over AF_UNIX
// stream sockets with arbitrary payloads, SCM_RIGHTS descriptor counts, and
// abrupt disconnects, asserting no panics, valid CLOEXEC state on retained
// descriptors, and zero FD leaks.
func FuzzPassFDHandleRequest(f *testing.F) {
	f.Add(false, []byte("FUSE"), uint8(1), true)
	f.Add(true, []byte("CLOSE"), uint8(1), true)
	f.Add(true, []byte(""), uint8(0), false)
	f.Add(false, []byte("FUSE"), uint8(2), true)
	f.Add(false, []byte("FUSE"), uint8(5), true)
	f.Add(false, make([]byte, 256), uint8(1), true)

	warmSrv, warmCli := makeUnixConnPair(f, nil)
	_ = warmSrv.Close()
	_ = syscall.Close(warmCli)

	f.Fuzz(func(t *testing.T, hasInitialFD bool, msg []byte, numFDs uint8, sendReply bool) {
		if len(msg) > 4096 {
			return
		}
		nFDs := int(numFDs % 7)

		saveAndResetPassFDGlobals(t)
		trackedFDs := make(map[string]struct{})

		securitytest.Run(t, passfdKnownIssues, func() {
			if hasInitialFD {
				rInitial, wInitial, err := os.Pipe()
				if err != nil {
					t.Fatalf("initial pipe: %v", err)
				}
				_ = wInitial.Close()
				dupFD, err := syscall.Dup(int(rInitial.Fd()))
				_ = rInitial.Close()
				if err != nil {
					t.Fatalf("dup initial fd: %v", err)
				}
				syscall.CloseOnExec(dupFD)
				recordLinuxFDTarget(trackedFDs, dupFD)
				fuseMu.Lock()
				fuseFd = dupFD
				fuseSetting = []byte("FUSE_OLD")
				fuseMu.Unlock()
			}

			srvConn, cliFD := makeUnixConnPair(t, trackedFDs)
			done := make(chan struct{})
			go func() {
				handleFDRequest(srvConn)
				close(done)
			}()

			recvBuf := make([]byte, 256)
			recvOOB := make([]byte, syscall.CmsgSpace(4*4))
			_, oobn, _, _, recvErr := syscall.Recvmsg(cliFD, recvBuf, recvOOB, MSG_CMSG_CLOEXEC)
			if recvErr == nil && oobn > 0 {
				if cmsgs, err := syscall.ParseSocketControlMessage(recvOOB[:oobn]); err == nil {
					for i := range cmsgs {
						if rights, err := syscall.ParseUnixRights(&cmsgs[i]); err == nil {
							for _, rfd := range rights {
								if rfd > 0 {
									_ = syscall.Close(rfd)
								}
							}
						}
					}
				}
			}

			if sendReply {
				var rights []byte
				var tempPipes []*os.File
				if nFDs > 0 {
					fds := make([]int, 0, nFDs)
					for i := 0; i < nFDs; i++ {
						pr, pw, err := os.Pipe()
						if err != nil {
							break
						}
						_ = pw.Close()
						tempPipes = append(tempPipes, pr)
						fd := int(pr.Fd())
						recordLinuxFDTarget(trackedFDs, fd)
						fds = append(fds, fd)
					}
					if len(fds) > 0 {
						rights = syscall.UnixRights(fds...)
					}
				}
				_ = syscall.Sendmsg(cliFD, msg, rights, nil, 0)
				for _, p := range tempPipes {
					_ = p.Close()
				}
			}
			_ = syscall.Close(cliFD)
			<-done

			fuseMu.Lock()
			retained := fuseFd
			fuseFd = 0
			fuseMu.Unlock()

			if retained > 0 {
				if runtime.GOOS == "linux" {
					flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(retained), syscall.F_GETFD, 0)
					if errno != 0 {
						securitytest.Violatef("retained fuseFd %d is not a valid open fd: %v", retained, errno)
					}
					if flags&syscall.FD_CLOEXEC == 0 {
						_ = syscall.Close(retained)
						securitytest.Violatef("retained fuseFd %d is missing FD_CLOEXEC", retained)
					}
				}
				_ = syscall.Close(retained)
			}

			if leaked := leakedLinuxFDTargets(t, trackedFDs); len(leaked) > 0 {
				securitytest.Violatef(
					"passfd handleFDRequest leaked file descriptors %v (hasInitialFD=%v nFDs=%d sendReply=%v)",
					leaked, hasInitialFD, nFDs, sendReply)
			}
		})
	})
}
