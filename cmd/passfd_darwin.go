package cmd

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const MSG_CMSG_CLOEXEC = 0

func peerCredUID(fd int) (uint32, error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	if cred.Version != 0 {
		return 0, fmt.Errorf("unexpected xucred version: %d", cred.Version)
	}
	return cred.Uid, nil
}
