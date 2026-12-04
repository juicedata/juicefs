package cmd

import (
	"syscall"

	"golang.org/x/sys/unix"
)

const MSG_CMSG_CLOEXEC = syscall.MSG_CMSG_CLOEXEC

func peerCredUID(fd int) (uint32, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return 0, err
	}
	return cred.Uid, nil
}
