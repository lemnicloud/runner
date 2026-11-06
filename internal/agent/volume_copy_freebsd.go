//go:build freebsd

package agent

import (
	"context"
	"os"

	"golang.org/x/sys/unix"
)

// FreeBSD 13 copy_file_range. x/sys does not wrap it. A nil offset uses the file position.
const sysCopyFileRange = 569

func copyFileRange(ctx context.Context, dst, src *os.File) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, _, errno := unix.Syscall6(sysCopyFileRange, uintptr(src.Fd()), 0, uintptr(dst.Fd()), 0, 1<<20, 0)
		if errno == 0 && n == 0 {
			return total, nil
		}
		if errno != 0 {
			if errno == unix.ENOSYS || errno == unix.EXDEV {
				more, copyErr := copyContext(ctx, dst, src)
				return total + more, copyErr
			}
			return total, errno
		}
		total += int64(n)
	}
}
