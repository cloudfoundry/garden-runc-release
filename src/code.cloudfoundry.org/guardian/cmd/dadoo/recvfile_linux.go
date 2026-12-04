package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// maxNameLen is the maximum length of the file name sent along with the fd.
const maxNameLen = 4096

// recvFile waits for a single file descriptor to be sent over the given
// AF_UNIX socket via SCM_RIGHTS. runc moved its equivalent helper
// (cmsg.RecvFile) into an internal package, so it is reimplemented here.
func recvFile(socket *os.File) (_ *os.File, err error) {
	name := make([]byte, maxNameLen)
	oob := make([]byte, unix.CmsgSpace(4))

	var n, oobn int
	for {
		n, oobn, _, _, err = unix.Recvmsg(int(socket.Fd()), name, oob, unix.MSG_CMSG_CLOEXEC)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return nil, os.NewSyscallError("recvmsg", err)
	}
	if n >= maxNameLen || oobn != len(oob) {
		return nil, fmt.Errorf("recvfile: incorrect number of bytes read (n=%d oobn=%d)", n, oobn)
	}

	scms, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return nil, err
	}

	// All received descriptors are installed in our fd table, so collect them
	// all in order to close every one on error (and every extra on success).
	var fds []int
	defer func() {
		for i, fd := range fds {
			if i == 0 && err == nil {
				continue
			}
			_ = unix.Close(fd)
		}
	}()
	for _, scm := range scms {
		if scm.Header.Type != unix.SCM_RIGHTS {
			continue
		}
		scmFds, perr := unix.ParseUnixRights(&scm)
		if perr != nil {
			return nil, perr
		}
		fds = append(fds, scmFds...)
	}

	if len(scms) != 1 {
		return nil, fmt.Errorf("recvfd: number of SCMs is not 1: %d", len(scms))
	}
	if len(fds) != 1 {
		return nil, fmt.Errorf("recvfd: number of fds is not 1: %d", len(fds))
	}
	return os.NewFile(uintptr(fds[0]), string(name[:n])), nil
}
