//go:build darwin

package agent

import (
	"os"

	"golang.org/x/sys/unix"
)

func setUserAttr(file *os.File, name, value string) error {
	return unix.Fsetxattr(int(file.Fd()), "user."+name, []byte(value), 0)
}

func getUserAttr(file *os.File, name string) (string, error) {
	size, err := unix.Fgetxattr(int(file.Fd()), "user."+name, nil)
	if err != nil || size <= 0 {
		return "", err
	}
	buf := make([]byte, size)
	n, err := unix.Fgetxattr(int(file.Fd()), "user."+name, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}
