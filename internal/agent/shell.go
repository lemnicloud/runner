package agent

import (
	"os"
	"strings"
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

func shellEnv(path string) []string {
	b, err := os.ReadFile(path)
	env := map[string]string{}
	if err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimPrefix(line, "export ")
			k, v, ok := strings.Cut(line, "=")
			if !ok || k == "" {
				continue
			}
			if u, ok := unshellQuote(v); ok {
				env[k] = u
			}
		}
	}
	if len(env) == 0 {
		env["HOME"] = "/home/svc"
		env["USER"] = "svc"
		env["LOGNAME"] = "svc"
		env["SHELL"] = "/bin/sh"
		env["PATH"] = "/usr/local/bin:/usr/bin:/bin"
	}
	env["TERM"] = "xterm-256color"
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// unshellQuote reverses shellQuote.
func unshellQuote(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != '\'' {
			b.WriteByte(s[i])
			continue
		}
		if strings.HasPrefix(s[i:], `'\''`) {
			b.WriteByte('\'')
			i += 3
			continue
		}
		return b.String(), i == len(s)-1
	}
	return "", false
}
