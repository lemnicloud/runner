//go:build freebsd

package agent

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

func setUserAttr(file *os.File, name, value string) error {
	b := []byte(value)
	if len(b) == 0 {
		b = []byte{0}
	}
	_, err := unix.ExtattrSetFd(int(file.Fd()), unix.EXTATTR_NAMESPACE_USER, name, uintptr(unsafe.Pointer(&b[0])), len(b))
	return err
}

func getUserAttr(file *os.File, name string) (string, error) {
	buf := make([]byte, 256)
	n, err := unix.ExtattrGetFd(int(file.Fd()), unix.EXTATTR_NAMESPACE_USER, name, uintptr(unsafe.Pointer(&buf[0])), len(buf))
	if err != nil || n <= 0 {
		return "", err
	}
	if n > len(buf) {
		n = len(buf)
	}
	return string(buf[:n]), nil
}
