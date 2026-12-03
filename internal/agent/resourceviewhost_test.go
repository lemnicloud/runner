//go:build freebsd && kmodhost

package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestResourceViewOnHost(t *testing.T) {
	if os.Getenv("ANGEL_RESOURCE_VIEW_HOST") != "1" {
		t.Skip("set ANGEL_RESOURCE_VIEW_HOST=1 on a FreeBSD test runner")
	}
	if os.Geteuid() != 0 {
		t.Fatal("run this test as root")
	}
	if view, err := requireResourceHiding(true); err != nil || !view {
		t.Fatalf("resource view not active: %v", err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	read := func(jail, name string) int64 {
		t.Helper()
		out, err := run("jexec", "-U", "nobody", jail, "/sbin/sysctl", "-n", name)
		if err != nil {
			t.Fatalf("%s %s: %v", jail, name, err)
		}
		result, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
		if err != nil {
			t.Fatalf("%s %s returned %q: %v", jail, name, out, err)
		}
		return result
	}

	pid := os.Getpid()
	cell := fmt.Sprintf("cview%dg1", pid)
	build := fmt.Sprintf("bview%d", pid)
	dir := t.TempDir()
	var placer cpuPlacer
	for _, jail := range []struct {
		name, placed string
		cpus, mib    int64
	}{
		{cell, `{"cpu":2,"memory_mb":512}`, 2, 512},
		{build, `{"cpu":0.5,"memory_mb":256}`, 1, 256},
	} {
		script, err := jailResourceScript(jail.name, []byte(jail.placed), true, &placer)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, jail.name+".sh")
		if err := os.WriteFile(path, []byte(script), 0600); err != nil {
			t.Fatal(err)
		}
		conf := filepath.Join(dir, jail.name+".conf")
		body := fmt.Sprintf("%s { path = /; persist; children.max = 0; exec.created = \"/bin/sh %s\"; }\n", jail.name, path)
		if err := os.WriteFile(conf, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = run("jail", "-r", jail.name)
			_, _ = run("rctl", "-r", "jail:"+jail.name)
		})
		if _, err := run("jail", "-f", conf, "-c", jail.name); err != nil {
			t.Fatal(err)
		}
		pageSize := read(jail.name, "hw.pagesize")
		for key, want := range map[string]int64{
			"hw.ncpu": jail.cpus, "kern.smp.cpus": jail.cpus,
			"hw.physmem": jail.mib << 20, "hw.realmem": jail.mib << 20,
			"hw.usermem":               jail.mib << 20,
			"hw.availpages":            (jail.mib << 20) / pageSize,
			"vm.stats.vm.v_page_count": (jail.mib << 20) / pageSize,
		} {
			if got := read(jail.name, key); got != want {
				t.Errorf("%s %s = %d, want %d", jail.name, key, got, want)
			}
		}
		out, err := run("jexec", "-U", "nobody", jail.name, "/usr/bin/getconf", "NPROCESSORS_ONLN")
		if err != nil || strings.TrimSpace(out) != strconv.FormatInt(jail.cpus, 10) {
			t.Errorf("%s getconf CPU count = %q, %v", jail.name, out, err)
		}
		out, err = run("jexec", "-U", "nobody", jail.name, "/usr/bin/getconf", "PHYS_PAGES")
		if err != nil || strings.TrimSpace(out) != strconv.FormatInt((jail.mib<<20)/pageSize, 10) {
			t.Errorf("%s getconf physical pages = %q, %v", jail.name, out, err)
		}
		if _, err := run("jexec", "-U", "nobody", jail.name, "/usr/bin/top", "-b", "-d", "1"); err != nil {
			t.Error(err)
		}
		if out, err := run("jexec", "-U", "nobody", jail.name, "/usr/sbin/swapinfo", "-k"); err != nil || strings.Contains(out, "/dev/") {
			t.Errorf("%s swapinfo = %q, %v", jail.name, out, err)
		}
		if got := read(jail.name, "vm.swap_total"); got != 0 {
			t.Errorf("%s swap total = %d, want 0", jail.name, got)
		}
	}

	// The jails have run processes, so their CPUs are fixed.
	if _, err := run("cpuset", "-l", "0", "-j", build); err == nil {
		t.Error("changed the CPUs of a jail that has run a process")
	}
	// A restarted runner reads the running jails back. CPU 0 is left to interrupts, and
	// beyond two CPUs the next half CPU avoids the one the half-CPU build holds.
	out, err := run("cpuset", "-g", "-j", build)
	if err != nil {
		t.Fatal(err)
	}
	buildCPUs, err := parseCPUMask(out)
	if err != nil {
		t.Fatal(err)
	}
	out, err = run("cpuset", "-g", "-s", "1")
	if err != nil {
		t.Fatal(err)
	}
	hostCPUs, err := parseCPUMask(out)
	if err != nil {
		t.Fatal(err)
	}
	var restarted cpuPlacer
	next, err := restarted.place(fmt.Sprintf("bnext%d", pid), 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0] == 0 || (len(hostCPUs) > 2 && slices.Contains(buildCPUs, next[0])) {
		t.Errorf("next half CPU placed on %v, build holds %v of %v", next, buildCPUs, hostCPUs)
	}

	incomplete := fmt.Sprintf("bempty%d", pid)
	if _, err := run("jail", "-c", "name="+incomplete, "path=/", "persist"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = run("jail", "-r", incomplete) })
	if _, err := run("jexec", "-U", "nobody", incomplete, "/usr/bin/env",
		"ANGEL_RESOURCE_VIEW_INCOMPLETE=1", testBinary, "-test.run", "^TestResourceViewIncomplete$"); err != nil {
		t.Fatal(err)
	}

	const free = "vm.stats.vm.v_free_count"
	cellBefore, buildBefore := read(cell, free), read(build, free)
	pageSize := read(cell, "hw.pagesize")
	noise := (8 << 20) / pageSize
	minDrop := (48 << 20) / pageSize
	probe := exec.Command("jexec", "-U", "nobody", cell, testBinary, "-test.run", "^TestResourceViewAllocator$")
	probe.Env = append(os.Environ(), "ANGEL_RESOURCE_VIEW_ALLOCATOR=1")
	probe.Stdout, probe.Stderr = os.Stdout, os.Stderr
	gate, err := probe.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := probe.Start(); err != nil {
		_ = gate.Close()
		t.Fatal(err)
	}
	defer func() {
		_ = gate.Close()
		if err := probe.Wait(); err != nil {
			t.Error(err)
		}
	}()
	waitUntil := func(predicate func() bool) bool {
		for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
			if predicate() {
				return true
			}
			time.Sleep(250 * time.Millisecond)
		}
		return false
	}
	if !waitUntil(func() bool { return cellBefore-read(cell, free) >= minDrop }) {
		t.Fatal("cell free memory did not follow the resident allocation")
	}
	if got := read(build, free); got < buildBefore-noise || got > buildBefore+noise {
		t.Errorf("idle build free memory changed from %d to %d pages", buildBefore, got)
	}
	if _, err := gate.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(func() bool { return read(cell, free) >= cellBefore-noise }) {
		t.Fatal("cell free memory did not recover after process exit")
	}
}

func TestResourceViewIncomplete(t *testing.T) {
	if os.Getenv("ANGEL_RESOURCE_VIEW_INCOMPLETE") != "1" {
		t.Skip("helper for TestResourceViewOnHost")
	}
	for _, key := range []string{"hw.physmem", "hw.availpages", "hw.ncpu"} {
		if _, err := unix.SysctlRaw(key); !errors.Is(err, unix.EPERM) {
			t.Errorf("incomplete jail read %s: %v, want EPERM", key, err)
		}
	}
}

func TestResourceViewAllocator(t *testing.T) {
	if os.Getenv("ANGEL_RESOURCE_VIEW_ALLOCATOR") != "1" {
		t.Skip("helper for TestResourceViewOnHost")
	}
	buffer := make([]byte, 64<<20)
	for i := 0; i < len(buffer); i += os.Getpagesize() {
		buffer[i] = 1
	}
	if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(buffer)
}
