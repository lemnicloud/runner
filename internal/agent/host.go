package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// run executes a host command and returns its combined output; failures include the output.
func run(name string, args ...string) (string, error) {
	return runInput("", name, args...)
}

func runInput(stdin, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

// runContext is run with a deadline: the command and what it started (git's HTTP helper, for
// one) are killed when ctx ends.
func runContext(ctx context.Context, name string, args ...string) (string, error) {
	return runContextEnv(ctx, nil, name, args...)
}

// runContextEnv is runContext with variables added to the runner's environment. They stay
// off the command line, and out of the error.
func runContextEnv(ctx context.Context, env []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	out := commandOutput{cancel: cancel}
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if out.exceeded {
		return out.String(), errCommandOutputLimit
	}
	if err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

const commandOutputLimit = 8 << 20

var errCommandOutputLimit = errors.New("command output exceeds 8 MiB")

// os/exec serializes writes when stdout and stderr share this writer.
type commandOutput struct {
	buffer   bytes.Buffer
	cancel   context.CancelFunc
	exceeded bool
}

func (o *commandOutput) String() string { return o.buffer.String() }

func (o *commandOutput) Write(p []byte) (int, error) {
	if len(p) > commandOutputLimit-o.buffer.Len() {
		n, _ := o.buffer.Write(p[:commandOutputLimit-o.buffer.Len()])
		o.exceeded = true
		o.cancel()
		return n, errCommandOutputLimit
	}
	return o.buffer.Write(p)
}

// A service's environment must never reach a process on the host: jexec is a dynamically
// linked program running as root, so LD_PRELOAD and the like would load tenant code there.
// jexec gets jailExecEnv, and the variables arrive on fd 3, read by a shell already inside
// the jail as svc. They stay off the command line, which other users on the host can see.
var jailExecEnv = []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin"}

// jailEnvPrelude starts a jailed shell command: it applies the script on fd 3 and closes it.
const jailEnvPrelude = `eval "$(/bin/cat <&3)"; exec 3<&-; `

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// accountEnv is a service's environment, with the service account's identity variables
// winning. PATH comes from the runtime when supplied, or uses the default search path.
// user is the login of UID 1000. home is that account's directory, /home/svc unless the
// template says otherwise.
func accountEnv(env map[string]string, user, home string) map[string]string {
	if user == "" {
		user = "svc"
	}
	if home == "" {
		home = "/home/svc"
	}
	merged := map[string]string{}
	for k, v := range env {
		merged[k] = v
	}
	for k, v := range map[string]string{"HOME": home, "USER": user, "LOGNAME": user, "SHELL": "/bin/sh"} {
		merged[k] = v
	}
	if _, ok := merged["PATH"]; !ok {
		merged["PATH"] = "/usr/local/bin:/usr/bin:/bin"
	}
	return merged
}

// serviceAccount reads the login and home of UID 1000 from a jail or template root.
func serviceAccount(root string) (name, home string, err error) {
	body, err := os.ReadFile(filepath.Join(root, "etc/passwd"))
	if err != nil {
		return "", "", fmt.Errorf("read passwd: %w", err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ":")
		if len(fields) < 7 || fields[2] != "1000" {
			continue
		}
		if !loginName(fields[0]) || !strings.HasPrefix(fields[5], "/") {
			return "", "", fmt.Errorf("UID 1000 has login %q and home %q", fields[0], fields[5])
		}
		return fields[0], fields[5], nil
	}
	return "", "", fmt.Errorf("template has no UID 1000")
}

func loginName(name string) bool {
	if name == "" || name == "root" || len(name) > 32 {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case i > 0 && (r >= '0' && r <= '9' || r == '-'):
		default:
			return false
		}
	}
	return true
}

// envScript is env as /bin/sh exports. A name that isn't a variable name is left out.
func envScript(env map[string]string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		if envKeyRe.MatchString(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "export %s=%s\n", k, shellQuote(env[k]))
	}
	return b.String()
}

// inputPipe returns the read end of a pipe that delivers s, for cmd.ExtraFiles. The caller
// closes it once the command has started.
func inputPipe(s string) (*os.File, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	go func() {
		_, _ = io.WriteString(w, s)
		_ = w.Close()
	}()
	return r, nil
}

func zfsExists(dataset string) bool {
	_, err := run("zfs", "list", "-H", "-o", "name", dataset)
	return err == nil
}

// errNotMounted is a dataset whose files aren't there, usually because its key isn't loaded.
// Its mountpoint is then an empty directory in the parent, which must never be used: a write
// would land outside the dataset, and unencrypted.
var errNotMounted = errors.New("dataset isn't mounted")

// zfsMountpoint is where a mounted dataset's files are.
func zfsMountpoint(dataset string) (string, error) {
	out, err := run("zfs", "list", "-H", "-o", "mounted,mountpoint", dataset)
	if err != nil {
		return "", err
	}
	mounted, dir, ok := strings.Cut(strings.TrimSpace(out), "\t")
	if !ok || mounted != "yes" {
		return "", fmt.Errorf("%s: %w", dataset, errNotMounted)
	}
	return dir, nil
}

func jailRunning(name string) bool {
	_, err := run("jls", "-j", name, "jid")
	return err == nil
}

// shellQuote quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
