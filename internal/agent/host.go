package agent

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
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

func zfsExists(dataset string) bool {
	_, err := run("zfs", "list", "-H", "-o", "name", dataset)
	return err == nil
}

func zfsMountpoint(dataset string) (string, error) {
	out, err := run("zfs", "get", "-H", "-o", "value", "mountpoint", dataset)
	return strings.TrimSpace(out), err
}

func jailRunning(name string) bool {
	_, err := run("jls", "-j", name, "jid")
	return err == nil
}

// shellQuote quotes s for /bin/sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
