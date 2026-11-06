//go:build darwin

package agent

import (
	"context"
	"io"
	"os"
)

func copyFileRange(ctx context.Context, dst, src *os.File) (int64, error) {
	return copyContext(ctx, dst, src)
}

var _ = io.EOF
