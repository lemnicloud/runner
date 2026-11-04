package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"angelcloud/backend/api"
)

// Every template gets these, whatever the runtime: the svc user, the mount points
// cells rely on, the jail resolver, and baked-in ldconfig hints.
const jailResolver = "100.96.0.53"

// ldconfigScript rebuilds the dynamic linker's hints the way /etc/rc.d/ldconfig
// would: the standard directories, plus each directory a package listed under
// /usr/local/libdata/ldconfig. Run inside the template, and again at cell start
// because the cell's private /var/run mount hides the template's hints file.
const ldconfigScript = `dirs="/lib /usr/lib /usr/local/lib"
if [ -d /usr/local/libdata/ldconfig ]; then
	for f in /usr/local/libdata/ldconfig/*; do
		[ -f "$f" ] || continue
		while IFS= read -r line || [ -n "$line" ]; do
			line=${line%%#*}
			set -- $line
			line=$1
			[ -n "$line" ] && [ -d "$line" ] && dirs="$dirs $line"
		done < "$f"
	done
fi
/sbin/ldconfig -elf $dirs`

func (a *Agent) templateDataset(rv api.RuntimeVersion) (dataset, snapshot string) {
	snap := a.cfg.ZFSPrefix + "/" + rv.Snapshot // templates/<runtime>/v<n>@ready
	ds, _, _ := strings.Cut(snap, "@")
	return ds, snap
}

// reconcileRuntimes builds queued runtime versions for this runner's pool.
func (a *Agent) reconcileRuntimes(ctx context.Context, snap *api.WatchResponse) {
	for _, rv := range snap.Runtimes {
		// Retired: nothing needs this template. Destroy it, and retry next pass if a
		// cell or build clone still holds the snapshot.
		if rv.Status == "retired" {
			ds, _ := a.templateDataset(rv)
			if zfsExists(ds) {
				if _, err := run("zfs", "destroy", "-r", ds); err != nil {
					a.log.Error("destroying runtime version", "runtime", rv.Runtime, "version", rv.Version, "error", err)
					continue
				}
				a.log.Info("runtime version destroyed", "runtime", rv.Runtime, "version", rv.Version)
			}
			// Another runner in the pool may still have a copy. The one that built it
			// reports once its dataset is gone, and the record is removed then.
			if rv.BuiltBy != "" && rv.BuiltBy != snap.Runner.ID {
				continue
			}
			a.reportRuntimeDestroyed(ctx, rv)
			continue
		}
		_, snapshot := a.templateDataset(rv)
		if zfsExists(snapshot) {
			if rv.Status != "ready" {
				a.reportRuntime(ctx, rv, "ready", "")
			}
			continue
		}
		if rv.Status == "ready" {
			continue // built by another runner in the pool; copying it over comes with multi-host
		}
		a.log.Info("building runtime version", "runtime", rv.Runtime, "version", rv.Version)
		a.reportRuntime(ctx, rv, "building", "")
		if err := a.buildTemplate(snap.Runner.ID, rv); err != nil {
			a.log.Error("runtime build failed", "runtime", rv.Runtime, "error", err)
			a.reportRuntime(ctx, rv, "failed", err.Error())
			continue
		}
		a.reportRuntime(ctx, rv, "ready", "")
		a.log.Info("runtime version ready", "runtime", rv.Runtime, "version", rv.Version)
	}
}

func (a *Agent) buildTemplate(runnerID string, rv api.RuntimeVersion) error {
	// Account 0 is the operator tenant. Service builds never use this path.
	meta := buildLogMeta{AllowZero: true, RuntimeID: rv.Runtime, RuntimeVersionID: rv.ID, RunnerID: runnerID}
	step := func(name string, args ...string) error {
		return a.runStream(meta, name, args...)
	}
	ds, snapshot := a.templateDataset(rv)
	if zfsExists(ds) {
		// A half-built template from an interrupted build; start over.
		if err := step("zfs", "destroy", "-r", ds); err != nil {
			return err
		}
	}
	if err := step("zfs", "create", "-p", ds); err != nil {
		return err
	}
	root, err := zfsMountpoint(ds)
	if err != nil {
		return err
	}

	var base, pkgs, setup, smoke []string
	var files []struct {
		Path, Contents, Mode string
	}
	_ = json.Unmarshal(rv.BasePackages, &base)
	_ = json.Unmarshal(rv.Packages, &pkgs)
	_ = json.Unmarshal(rv.SetupCommands, &setup)
	_ = json.Unmarshal(rv.SmokeTests, &smoke)
	_ = json.Unmarshal(rv.Files, &files)

	abi, err := a.runCapture(meta, "pkg", "config", "abi")
	if err != nil {
		return err
	}
	osv, _ := a.runCapture(meta, "uname", "-U")
	pkg := []string{"--rootdir", root, "-o", "ABI=" + strings.TrimSpace(abi), "-o", "OSVERSION=" + strings.TrimSpace(osv)}

	// pkg verifies signatures with keys inside the root.
	if err := step("install", "-d", filepath.Join(root, "usr/share/keys")); err != nil {
		return err
	}
	if err := step("sh", "-c", "cp -R /usr/share/keys/pkg* "+shellQuote(filepath.Join(root, "usr/share/keys"))+"/"); err != nil {
		return err
	}
	if err := step("pkg", append(pkg, append([]string{"install", "-y", "--repository", "FreeBSD-base"}, base...)...)...); err != nil {
		return err
	}
	if len(pkgs) > 0 {
		if err := step("pkg", append(pkg, append([]string{"install", "-y", "--repository", "FreeBSD-ports"}, pkgs...)...)...); err != nil {
			return err
		}
	}

	if err := step("pw", "-R", root, "useradd", "svc", "-u", "1000", "-d", "/home/svc", "-s", "/usr/sbin/nologin", "-c", "angelcloud service"); err != nil {
		return err
	}
	for _, d := range []string{"srv", "var/run", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			return err
		}
	}
	if err := step("install", "-d", "-o", "1000", "-g", "1000", filepath.Join(root, "home/svc")); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "etc/resolv.conf"), []byte("nameserver "+jailResolver+"\n"), 0o644); err != nil {
		return err
	}
	for _, f := range files {
		mode, err := strconv.ParseUint(f.Mode, 8, 32)
		if err != nil {
			mode = 0o644
		}
		p := filepath.Join(root, filepath.Clean("/"+f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(f.Contents), os.FileMode(mode)); err != nil {
			return err
		}
	}
	for _, c := range setup {
		if err := step("chroot", root, "/bin/sh", "-c", c); err != nil {
			return err
		}
	}

	// Jails never run /etc/rc, which is what reads the extra directories ports list
	// under /usr/local/libdata/ldconfig (LLVM, Perl, and so on).
	if err := step("chroot", root, "/bin/sh", "-c", ldconfigScript); err != nil {
		return err
	}
	if err := a.checkLibraries(meta, root); err != nil {
		return err
	}
	for _, c := range smoke {
		if err := step("chroot", root, "/bin/sh", "-c", c); err != nil {
			return fmt.Errorf("smoke test %q: %w", c, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(root, "var/cache/pkg"))
	_ = os.RemoveAll(filepath.Join(root, "var/db/pkg/repos"))

	if err := step("zfs", "snapshot", snapshot); err != nil {
		return err
	}
	err = step("zfs", "set", "readonly=on", ds)
	return err
}

// checkLibraries fails if any binary under /usr/local needs a library the template lacks.
// Ports assume a full base system; the minimal jail set doesn't have everything.
func (a *Agent) checkLibraries(meta buildLogMeta, root string) error {
	if _, err := os.Stat(filepath.Join(root, "usr/local")); err != nil {
		return nil
	}
	out, _ := a.runCapture(meta, "chroot", root, "/bin/sh", "-c",
		`find /usr/local -type f \( -perm -100 -o -name '*.so*' \) -exec ldd {} + 2>/dev/null | grep 'not found' | sort -u`)
	if missing := strings.TrimSpace(out); missing != "" {
		return fmt.Errorf("missing libraries:\n%s", missing)
	}
	return nil
}

func (a *Agent) reportRuntimeDestroyed(ctx context.Context, rv api.RuntimeVersion) {
	if _, err := a.client.call(ctx, http.MethodPost, "/internal/runtime-versions/"+rv.ID+"/status", map[string]any{"destroyed": true}, nil); err != nil {
		a.log.Warn("reporting destroyed runtime version", "error", err)
	}
}

func (a *Agent) reportRuntime(ctx context.Context, rv api.RuntimeVersion, status, buildLog string) {
	body := map[string]any{"status": status, "build_log": buildLog}
	if status == "ready" {
		ds, _ := a.templateDataset(rv)
		root, _ := zfsMountpoint(ds)
		fv, _ := run("chroot", root, "/bin/freebsd-version", "-u")
		osv, _ := run("uname", "-U")
		size, _ := run("zfs", "get", "-Hp", "-o", "value", "used", ds)
		pkgs, _ := run("pkg", "--rootdir", root, "query", "%n-%v")
		body["freebsd_version"] = strings.TrimSpace(fv)
		body["osversion"] = atoi(osv)
		body["size_bytes"] = atoi(size)
		body["packages"] = strings.Fields(pkgs)
	}
	if _, err := a.client.call(ctx, http.MethodPost, "/internal/runtime-versions/"+rv.ID+"/status", body, nil); err != nil {
		a.log.Warn("reporting runtime version", "error", err)
	}
}
