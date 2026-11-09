package agent

import (
	"io"
	"os"
	"strings"
	"syscall"
)

// shellProgram is the runtime's shell. Anything that is not a plain absolute path is refused.
func shellProgram(path string) string {
	if path == "" || len(path) > 200 || !strings.HasPrefix(path, "/") || strings.Contains(path, "..") {
		return ""
	}
	for _, r := range path {
		switch {
		case r == '/' || r == '.' || r == '_' || r == '-' || r == '+':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		default:
			return ""
		}
	}
	return path
}

// shellEnvScript is what a console shell applies inside the jail: the cell's env file, or the
// account's variables when it can't be read. Its contents are only ever run as svc in the jail.
func shellEnvScript(path, user, home string) string {
	script := envScript(accountEnv(nil, user, home))
	if f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); err == nil {
		defer f.Close()
		if fi, err := f.Stat(); err == nil && fi.Mode().IsRegular() {
			if b, err := io.ReadAll(f); err == nil && len(b) > 0 {
				script = string(b)
			}
		}
	}
	return script + "export TERM=xterm-256color\n"
}
