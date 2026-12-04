package main

import (
	"io"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sys/unix"
)

var _ = Describe("recvFile", func() {
	var (
		sender   int
		receiver *os.File
		r, w     *os.File
	)

	openFDCount := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		Expect(err).NotTo(HaveOccurred())
		return len(entries)
	}

	newPipe := func() (*os.File, *os.File) {
		pr, pw, err := os.Pipe()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			_ = pr.Close()
			_ = pw.Close()
		})
		return pr, pw
	}

	BeforeEach(func() {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
		Expect(err).NotTo(HaveOccurred())
		sender = fds[0]
		receiver = os.NewFile(uintptr(fds[1]), "receiver")
		DeferCleanup(func() {
			_ = unix.Close(sender)
			_ = receiver.Close()
		})

		r, w = newPipe()
	})

	Context("when exactly one fd is sent", func() {
		It("returns a usable, close-on-exec file with the sent name", func() {
			Expect(unix.Sendmsg(sender, []byte("my-file"), unix.UnixRights(int(w.Fd())), nil, 0)).To(Succeed())

			f, err := recvFile(receiver)
			Expect(err).NotTo(HaveOccurred())
			defer f.Close()

			Expect(f.Name()).To(Equal("my-file"))

			_, err = f.WriteString("hello")
			Expect(err).NotTo(HaveOccurred())
			buf := make([]byte, 5)
			_, err = io.ReadFull(r, buf)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(buf)).To(Equal("hello"))

			flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFD, 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(flags & unix.FD_CLOEXEC).NotTo(BeZero())
		})
	})

	Context("when no fd is sent", func() {
		It("returns an error", func() {
			Expect(unix.Sendmsg(sender, []byte("name"), nil, nil, 0)).To(Succeed())

			_, err := recvFile(receiver)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("when two fds are sent", func() {
		It("returns an error and closes the received fds", func() {
			_, w2 := newPipe()

			before := openFDCount()
			Expect(unix.Sendmsg(sender, []byte("name"), unix.UnixRights(int(w.Fd()), int(w2.Fd())), nil, 0)).To(Succeed())

			_, err := recvFile(receiver)
			Expect(err).To(HaveOccurred())
			Expect(openFDCount()).To(Equal(before))
		})
	})

	Context("when the message is not SCM_RIGHTS", func() {
		It("returns an error", func() {
			cred := unix.UnixCredentials(&unix.Ucred{Pid: int32(os.Getpid()), Uid: uint32(os.Getuid()), Gid: uint32(os.Getgid())})
			Expect(unix.Sendmsg(sender, []byte("name"), cred, nil, 0)).To(Succeed())

			_, err := recvFile(receiver)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("when the name is maxNameLen-1 bytes", func() {
		It("succeeds", func() {
			name := strings.Repeat("a", maxNameLen-1)
			Expect(unix.Sendmsg(sender, []byte(name), unix.UnixRights(int(w.Fd())), nil, 0)).To(Succeed())

			f, err := recvFile(receiver)
			Expect(err).NotTo(HaveOccurred())
			defer f.Close()
			Expect(f.Name()).To(HaveLen(maxNameLen - 1))
		})
	})

	Context("when the name is maxNameLen bytes", func() {
		It("returns an error and closes the received fd", func() {
			name := strings.Repeat("a", maxNameLen)

			before := openFDCount()
			Expect(unix.Sendmsg(sender, []byte(name), unix.UnixRights(int(w.Fd())), nil, 0)).To(Succeed())

			_, err := recvFile(receiver)
			Expect(err).To(HaveOccurred())
			Expect(openFDCount()).To(Equal(before))
		})
	})
})
