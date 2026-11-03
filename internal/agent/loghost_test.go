//go:build freebsd && loghost

package agent

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFreeBSDDaemonSyslogReconnect is an opt-in root host test. ANGEL_LOGHOST_ROOT must
// name a throwaway writable clone of a ready runtime root; the test mounts a private
// tmpfs directory at its /var/run, starts a jail, and removes everything it creates.
func TestFreeBSDDaemonSyslogReconnect(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	root := os.Getenv("ANGEL_LOGHOST_ROOT")
	if root == "" {
		t.Skip("set ANGEL_LOGHOST_ROOT to a throwaway runtime root")
	}
	private := t.TempDir()
	target := filepath.Join(root, "var/run")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	loghostRun(t, "mount", "-t", "nullfs", private, target)
	defer exec.Command("umount", target).Run()

	listen := func() *net.UnixConn {
		path := filepath.Join(private, "log")
		_ = os.Remove(path)
		conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o666); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	conn := listen()
	defer conn.Close()

	name := "angel-loghost-" + strings.ToLower(randomHostTestID(t))
	loghostRun(t, "jail", "-c", "name="+name, "path="+root, "host.hostname="+name, "persist")
	defer exec.Command("jail", "-r", name).Run()
	command := `i=0; while [ $i -lt 100 ]; do echo stdout-$i; echo stderr-$i >&2; sleep .1; i=$((i+1)); done`
	// jail -c captures startup errors. -f must close daemon's inherited descriptors so that
	// capture reaches EOF immediately, while -S still forwards the workload's output.
	started := time.Now()
	out, err := exec.Command("jexec", name, "/usr/sbin/daemon", "-f", "-S", "-m", "3", "-l", "local0", "-s", "info", "-T", "angel-workload", "/bin/sh", "-c", command).CombinedOutput()
	if err != nil {
		t.Fatalf("starting daemon workload: %v\n%s", err, out)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("daemon kept the jail startup pipe open for %s", elapsed)
	}

	readUntil := func(c *net.UnixConn, want string) {
		t.Helper()
		buf := make([]byte, 64<<10)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			n, _, err := c.ReadFromUnix(buf)
			if err == nil && strings.Contains(string(buf[:n]), want) {
				return
			}
		}
		t.Fatalf("did not receive %q", want)
	}
	readUntil(conn, "stdout-")
	readUntil(conn, "stderr-")

	// Removing and recreating the listener models a runner restart. The workload and its
	// daemon stay up; FreeBSD libc must reconnect to the replacement /var/run/log socket.
	_ = conn.Close()
	_ = os.Remove(filepath.Join(private, "log"))
	time.Sleep(300 * time.Millisecond)
	conn = listen()
	readUntil(conn, "stdout-")
	readUntil(conn, "stderr-")

	for _, legacy := range []string{filepath.Join(private, "service.log"), filepath.Join(private, "console.log")} {
		if _, err := os.Stat(legacy); !os.IsNotExist(err) {
			t.Fatalf("legacy log file exists: %s", legacy)
		}
	}
}

func loghostRun(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

func randomHostTestID(t *testing.T) string {
	t.Helper()
	f, err := os.CreateTemp("", "id")
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(f.Name())
	_ = f.Close()
	_ = os.Remove(f.Name())
	return name
}
