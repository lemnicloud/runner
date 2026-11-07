package agent

import "testing"

func TestDownloadSize(t *testing.T) {
	for _, c := range []struct{ total, offset, length, want int64 }{
		{10, 0, 0, 10},
		{10, 0, 2, 2},
		{10, 4, 0, 6},
		{10, 4, 100, 6},
		{10, 8, 5, 2},
		{10, 10, 0, 0},
		{10, 20, 0, 0},
		{0, 0, 0, 0},
	} {
		if got := downloadSize(c.total, c.offset, c.length); got != c.want {
			t.Errorf("downloadSize(%d, %d, %d) = %d, want %d", c.total, c.offset, c.length, got, c.want)
		}
	}
}
