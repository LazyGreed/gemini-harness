package compute

import (
	endian "encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
)

// An offline network namespace still permits connections to pathname AF_UNIX
// sockets on shared volumes. Permit connected stream socket pairs, which
// cannot address other sockets. Block io_uring as well so that
// operations cannot run through an alternate syscall interface.
func newSocketFilter() (*os.File, error) {
	const (
		auditAMD64    = 0xc000003e
		auditARM64    = 0xc00000b7
		x32SyscallBit = 0x40000000
		uringSetup    = 425
		killProcess   = 0x80000000
		allow         = 0x7fff0000
		deny          = 0x00050000 | uint32(syscall.EPERM)
		load          = syscall.BPF_LD | syscall.BPF_W | syscall.BPF_ABS
		equal         = syscall.BPF_JMP | syscall.BPF_JEQ | syscall.BPF_K
		checkBits     = syscall.BPF_JMP | syscall.BPF_JSET | syscall.BPF_K
		ret           = syscall.BPF_RET | syscall.BPF_K
	)
	var arch, socket, socketpair uint32
	switch runtime.GOARCH {
	case "amd64":
		arch, socket, socketpair = auditAMD64, 41, 53
	case "arm64":
		arch, socket, socketpair = auditARM64, 198, 199
	default:
		return nil, errors.New("compute socket isolation requires Linux amd64 or arm64")
	}
	filter := []syscall.SockFilter{
		{Code: load, K: 4}, // seccomp_data.arch
		{Code: equal, Jt: 1, K: arch},
		{Code: ret, K: killProcess},
		{Code: load, K: 0}, // seccomp_data.nr
		{Code: checkBits, Jf: 1, K: x32SyscallBit},
		{Code: ret, K: killProcess},
		{Code: equal, Jt: 7, K: uringSetup},
		{Code: equal, Jt: 4, K: socket},
		{Code: equal, Jf: 6, K: socketpair},
		{Code: load, K: 24}, // seccomp_data.args[1], low word
		{Code: syscall.BPF_ALU | syscall.BPF_AND | syscall.BPF_K, K: 0xf},
		{Code: equal, Jt: 3, K: syscall.SOCK_STREAM},
		{Code: load, K: 16}, // seccomp_data.args[0], low word
		{Code: equal, Jf: 1, K: syscall.AF_UNIX},
		{Code: ret, K: deny},
		{Code: ret, K: allow},
	}
	file, err := os.CreateTemp("", "compute-seccomp-*")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		return nil, err
	}
	if err := endian.Write(file, endian.NativeEndian, filter); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

const commandFileName = "\x00compute command descriptor"

// Reopen the pinned file with its own offset and an ownership marker that an
// OS pathname cannot contain. The latter leaves job-manager FDs untouched.
func openCommandFile(file *os.File) (*os.File, error) {
	fd, err := syscall.Open(fmt.Sprintf("/proc/self/fd/%d", file.Fd()), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	runtime.KeepAlive(file)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), commandFileName), nil
}
