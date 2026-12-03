//go:build kmodhost

package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestResourceHidingOnHost creates three minimal jails: names shaped like a
// cell and a build must be filtered, while an unrelated jail must not be.
// Run only on a disposable/test runner host as root with ANGEL_KMODHOST=1.
func TestResourceHidingOnHost(t *testing.T) {
	if os.Getenv("ANGEL_KMODHOST") != "1" {
		t.Skip("set ANGEL_KMODHOST=1 on a FreeBSD runner host")
	}
	if out, err := exec.Command("id", "-u").Output(); err != nil || strings.TrimSpace(string(out)) != "0" {
		t.Fatal("run this test as root")
	}
	if _, err := requireResourceHiding(false); err != nil {
		t.Fatal(err)
	}

	suffix := strconv.Itoa(os.Getpid())
	targets := []string{"ctest" + suffix + "g1", "btest" + suffix}
	unrelated := "utest" + suffix
	all := append(append([]string{}, targets...), unrelated)
	for _, name := range all {
		out, err := run("jail", "-c", "name="+name, "path=/", "persist", "children.max=0")
		if err != nil {
			t.Fatalf("create %s: %v: %s", name, err, out)
		}
		name := name
		t.Cleanup(func() { _, _ = run("jail", "-r", name) })
	}

	denied := []string{
		"vm.loadavg",
		"hw.physmem", "vm.stats.vm.v_free_count", "vfs.bufspace",
		"kstat.zfs.misc.arcstats.size", "vm.swap_total",
	}
	for _, name := range []string{
		"dev.cpu.0.cx_usage", "dev.cpu.0.cx_usage_counters",
		"dev.cpu.0.freq", "dev.cpu.0.temperature",
	} {
		if _, err := run("sysctl", "-n", name); err == nil {
			denied = append(denied, name)
		}
	}
	allowedCPU := []string{
		"hw.ncpu", "kern.smp.cpus",
		"kern.sched.topology_spec", "kern.cp_time", "kern.cp_times",
	}
	// Hardware identity is checked where the host has it: arm64 has no hw.clockrate.
	for _, name := range []string{"hw.model", "hw.clockrate"} {
		if out, err := run("sysctl", "-n", name); err == nil && strings.TrimSpace(out) != "" {
			allowedCPU = append(allowedCPU, name)
		}
	}
	before := sysctlForTest(t, "security.mac.angelcloud.denied")
	for _, jail := range targets {
		for _, name := range denied {
			if out, err := run("jexec", jail, "sysctl", "-n", name); err == nil && strings.TrimSpace(out) != "" {
				t.Errorf("%s read protected %s: %s", jail, name, strings.TrimSpace(out))
			}
		}
		if out, err := run("jexec", jail, "sysctl", "-n", "vm.stats.vm.v_page_size"); err != nil || strings.TrimSpace(out) == "" {
			t.Errorf("%s cannot read page size: %v: %s", jail, err, strings.TrimSpace(out))
		}
		for _, name := range allowedCPU {
			if out, err := run("jexec", jail, "sysctl", "-n", name); err != nil || strings.TrimSpace(out) == "" {
				t.Errorf("%s cannot read CPU information %s: %v: %s", jail, name, err, strings.TrimSpace(out))
			}
		}
	}
	for _, name := range denied {
		if out, err := run("jexec", unrelated, "sysctl", "-n", name); err != nil || strings.TrimSpace(out) == "" {
			t.Errorf("unrelated jail cannot read %s: %v: %s", name, err, strings.TrimSpace(out))
		}
		if out, err := run("sysctl", "-n", name); err != nil || strings.TrimSpace(out) == "" {
			t.Errorf("host cannot read %s: %v: %s", name, err, strings.TrimSpace(out))
		}
	}
	after := sysctlForTest(t, "security.mac.angelcloud.denied")
	if before == after {
		t.Error("denied counter did not increase")
	}
}

// TestDiskVisibilityOnHost needs a throwaway writable clone of a runtime root.
// It mounts a fake release and volume exactly as a cell does, then verifies
// that only the volume is visible through statfs/getfsstat.
func TestDiskVisibilityOnHost(t *testing.T) {
	if os.Getenv("ANGEL_KMODHOST") != "1" {
		t.Skip("set ANGEL_KMODHOST=1 on a FreeBSD runner host")
	}
	root := os.Getenv("ANGEL_KMODHOST_ROOT")
	if root == "" {
		t.Skip("set ANGEL_KMODHOST_ROOT to a throwaway writable runtime clone")
	}
	if out, err := exec.Command("id", "-u").Output(); err != nil || strings.TrimSpace(string(out)) != "0" {
		t.Fatal("run this test as root")
	}
	if _, err := requireResourceHiding(false); err != nil {
		t.Fatal(err)
	}

	sources := t.TempDir()
	repo := filepath.Join(sources, "release")
	volume := filepath.Join(sources, "volume")
	if err := os.MkdirAll(filepath.Join(repo, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := filepath.Join(root, "srv")
	volumeTarget := filepath.Join(srv, "data")
	if out, err := run("mount", "-t", "nullfs", "-o", "ro", repo, srv); err != nil {
		t.Fatalf("mount release: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = run("umount", "-f", srv) })
	if out, err := run("mount", "-t", "nullfs", volume, volumeTarget); err != nil {
		t.Fatalf("mount volume: %v: %s", err, out)
	}
	t.Cleanup(func() { _, _ = run("umount", "-f", volumeTarget) })

	jail := "cdisk" + strconv.Itoa(os.Getpid()) + "g1"
	out, err := run("jail", "-c", "name="+jail, "path="+root, "persist",
		"enforce_statfs=1", "children.max=0")
	if err != nil {
		t.Fatalf("create %s: %v: %s", jail, err, out)
	}
	t.Cleanup(func() { _, _ = run("jail", "-r", jail) })

	if out, err := run("jexec", jail, "/bin/df", "-h"); err != nil {
		t.Fatalf("list visible filesystems: %v: %s", err, out)
	} else {
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 2 || !strings.HasSuffix(lines[1], " /srv/data") {
			t.Errorf("df did not show only the volume:\n%s", out)
		}
	}
	for _, hidden := range []string{"/", "/srv", "/var/run"} {
		if out, err := run("jexec", jail, "/bin/df", "-h", hidden); err == nil {
			t.Errorf("df exposed %s:\n%s", hidden, out)
		}
	}
	if out, err := run("jexec", jail, "/bin/df", "-h", "/srv/data"); err != nil {
		t.Errorf("df hid the volume: %v: %s", err, out)
	}
}

func sysctlForTest(t *testing.T, name string) string {
	t.Helper()
	out, err := run("sysctl", "-n", name)
	if err != nil {
		t.Fatalf("sysctl %s: %v", name, err)
	}
	return strings.TrimSpace(out)
}
