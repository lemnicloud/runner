package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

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
				a.reportRuntime(ctx, rv, "ready")
			}
			continue
		}
		if rv.Status == "ready" {
			continue // built by another runner in the pool; copying it over comes with multi-host
		}
		a.log.Info("building runtime version", "runtime", rv.Runtime, "version", rv.Version)
		a.reportRuntime(ctx, rv, "building")
		if err := a.buildTemplate(snap.Runner.ID, rv); err != nil {
			a.log.Error("runtime build failed", "runtime", rv.Runtime, "version", rv.Version, "runtime_version", rv.ID, "error", err)
			a.reportRuntime(ctx, rv, "failed")
			continue
		}
		a.reportRuntime(ctx, rv, "ready")
		a.log.Info("runtime version ready", "runtime", rv.Runtime, "version", rv.Version)
	}
}

func (a *Agent) buildTemplate(runnerID string, rv api.RuntimeVersion) (buildErr error) {
	// Account 0 is the operator tenant. Never include file contents or shell
	// script text in progress messages; child stdout/stderr remains streamed.
	meta := buildLogMeta{AllowZero: true, RuntimeID: rv.Runtime, RuntimeVersionID: rv.ID, RunnerID: runnerID}
	emit := func(message string) { a.logs.writeText(meta, message) }
	progress := runtimeBuildProgress{emit: emit}
	step := func(name string, args ...string) error { return a.runStream(meta, name, args...) }
	ds, snapshot := a.templateDataset(rv)
	started := time.Now()
	emit(fmt.Sprintf("BUILD START runtime=%q version=%d runtime_version=%q runner=%q dataset=%q snapshot=%q", rv.Runtime, rv.Version, rv.ID, runnerID, ds, snapshot))
	defer func() {
		if buildErr != nil {
			emit(fmt.Sprintf("BUILD FAILED after %s: %s", time.Since(started).Round(time.Millisecond), buildErr))
		} else {
			emit(fmt.Sprintf("BUILD READY after %s: snapshot=%q", time.Since(started).Round(time.Millisecond), snapshot))
		}
	}()
	var base, pkgs, setup, smoke []string
	var files []api.RuntimeFile
	if err := progress.stage("Decode runtime definition", func() error {
		for _, field := range []struct {
			name   string
			data   json.RawMessage
			target any
		}{
			{"base_packages", rv.BasePackages, &base}, {"packages", rv.Packages, &pkgs}, {"setup_commands", rv.SetupCommands, &setup}, {"smoke_tests", rv.SmokeTests, &smoke}, {"files", rv.Files, &files},
		} {
			if len(strings.TrimSpace(string(field.data))) == 0 {
				continue
			}
			if err := json.Unmarshal(field.data, field.target); err != nil {
				return fmt.Errorf("decode %s: %w", field.name, err)
			}
		}
		if len(base) == 0 {
			return fmt.Errorf("base_packages must not be empty")
		}
		emit(fmt.Sprintf("Definition: %d base packages, %d ports packages, %d files, %d setup commands, %d smoke tests", len(base), len(pkgs), len(files), len(setup), len(smoke)))
		return nil
	}); err != nil {
		return err
	}
	var root string
	if err := progress.stage("Prepare ZFS template dataset", func() error {
		emit("Checking for an interrupted build at " + ds)
		if zfsExists(ds) {
			emit("Removing the existing partial template before rebuilding")
			if err := step("zfs", "destroy", "-r", ds); err != nil {
				return err
			}
		}
		if err := step("zfs", "create", "-p", ds); err != nil {
			return err
		}
		mountpoint, err := a.runCapture(meta, "zfs", "get", "-H", "-o", "value", "mountpoint", ds)
		if err != nil {
			return err
		}
		root = strings.TrimSpace(mountpoint)
		if !filepath.IsAbs(root) {
			return fmt.Errorf("dataset has no absolute mountpoint: %q", root)
		}
		emit("Template root: " + root)
		return nil
	}); err != nil {
		return err
	}
	var pkg []string
	if err := progress.stage("Detect host ABI and OS version", func() error {
		abi, err := a.runCapture(meta, "pkg", "config", "abi")
		if err != nil {
			return err
		}
		osv, err := a.runCapture(meta, "uname", "-U")
		if err != nil {
			return err
		}
		abi, osv = strings.TrimSpace(abi), strings.TrimSpace(osv)
		if abi == "" || osv == "" {
			return fmt.Errorf("empty host ABI or OS version")
		}
		emit(fmt.Sprintf("Package target: ABI=%s OSVERSION=%s", abi, osv))
		pkg = []string{"--rootdir", root, "-o", "ABI=" + abi, "-o", "OSVERSION=" + osv}
		return nil
	}); err != nil {
		return err
	}
	if err := progress.stage("Install package trust keys", func() error {
		if err := step("install", "-d", filepath.Join(root, "usr/share/keys")); err != nil {
			return err
		}
		return step("sh", "-c", "cp -R /usr/share/keys/pkg* "+shellQuote(filepath.Join(root, "usr/share/keys"))+"/")
	}); err != nil {
		return err
	}
	if err := progress.stage("Install FreeBSD base packages", func() error {
		emit(fmt.Sprintf("FreeBSD-base: %d requested packages: %s", len(base), strings.Join(base, ", ")))
		return step("pkg", append(pkg, append([]string{"install", "-y", "--repository", "FreeBSD-base"}, base...)...)...)
	}); err != nil {
		return err
	}
	if err := progress.stage("Install FreeBSD ports packages", func() error {
		if len(pkgs) == 0 {
			emit("Skipped: no ports packages requested")
			return nil
		}
		emit(fmt.Sprintf("FreeBSD-ports: %d requested packages: %s", len(pkgs), strings.Join(pkgs, ", ")))
		return step("pkg", append(pkg, append([]string{"install", "-y", "--repository", "FreeBSD-ports"}, pkgs...)...)...)
	}); err != nil {
		return err
	}
	if err := progress.stage("Create svc account and template directories", func() error {
		if err := step("pw", "-R", root, "useradd", "svc", "-u", "1000", "-d", "/home/svc", "-s", "/usr/sbin/nologin", "-c", "angelcloud service"); err != nil {
			return err
		}
		for _, dir := range []string{"srv", "var/run", "tmp"} {
			emit(fmt.Sprintf("Creating /%s mode=0755", dir))
			if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
				return fmt.Errorf("create /%s: %w", dir, err)
			}
		}
		if err := step("install", "-d", "-o", "1000", "-g", "1000", filepath.Join(root, "home/svc")); err != nil {
			return err
		}
		emit(fmt.Sprintf("Writing /etc/resolv.conf mode=0644 resolver=%s", jailResolver))
		return os.WriteFile(filepath.Join(root, "etc/resolv.conf"), []byte("nameserver "+jailResolver+"\n"), 0644)
	}); err != nil {
		return err
	}
	if err := progress.stage("Install runtime files and ownership", func() error {
		if len(files) == 0 {
			emit("Skipped: no runtime files requested")
			return nil
		}
		return installRuntimeFilesLogged(root, files, emit)
	}); err != nil {
		return err
	}
	if err := progress.stage("Run setup commands", func() error {
		if len(setup) == 0 {
			emit("Skipped: no setup commands configured")
			return nil
		}
		for i, script := range setup {
			commandMeta := meta
			commandMeta.CommandLabel = fmt.Sprintf("setup command %d/%d", i+1, len(setup))
			if err := a.runStream(commandMeta, "chroot", root, "/bin/sh", "-c", script); err != nil {
				return fmt.Errorf("setup command %d/%d: %w", i+1, len(setup), err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := progress.stage("Refresh linker hints and verify shared libraries", func() error {
		if err := step("chroot", root, "/bin/sh", "-c", ldconfigScript); err != nil {
			return err
		}
		return a.checkLibraries(meta, root)
	}); err != nil {
		return err
	}
	if err := progress.stage("Run smoke tests", func() error {
		if len(smoke) == 0 {
			emit("Skipped: no smoke tests configured")
			return nil
		}
		for i, script := range smoke {
			commandMeta := meta
			commandMeta.CommandLabel = fmt.Sprintf("smoke test %d/%d", i+1, len(smoke))
			if err := a.runStream(commandMeta, "chroot", root, "/bin/sh", "-c", script); err != nil {
				return fmt.Errorf("smoke test %d/%d: %w", i+1, len(smoke), err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return progress.stage("Clean package caches and publish read-only snapshot", func() error {
		for _, dir := range []string{"var/cache/pkg", "var/db/pkg/repos"} {
			emit("Removing /" + dir)
			if err := os.RemoveAll(filepath.Join(root, dir)); err != nil {
				emit(fmt.Sprintf("WARNING: optional cache cleanup /%s: %s", dir, err))
			}
		}
		if err := step("zfs", "snapshot", snapshot); err != nil {
			return err
		}
		return step("zfs", "set", "readonly=on", ds)
	})
}

// checkLibraries fails if any binary under /usr/local needs a library the template lacks.
// Ports assume a full base system; the minimal jail set doesn't have everything.
func (a *Agent) checkLibraries(meta buildLogMeta, root string) error {
	if _, err := os.Stat(filepath.Join(root, "usr/local")); os.IsNotExist(err) {
		a.logs.writeText(meta, "Skipped shared-library scan: /usr/local does not exist")
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect /usr/local: %w", err)
	}
	meta.CommandLabel = "shared-library dependency scan"
	out, err := a.runCapture(meta, "chroot", root, "/bin/sh", "-c",
		`find /usr/local -type f \( -perm -100 -o -name '*.so*' \) -exec ldd {} + 2>/dev/null | grep 'not found' | sort -u`)
	if err != nil {
		return fmt.Errorf("shared-library scan: %w", err)
	}
	if missing := strings.TrimSpace(out); missing != "" {
		return fmt.Errorf("missing libraries:\n%s", missing)
	}
	a.logs.writeText(meta, "Shared-library scan passed: no missing dependencies found")
	return nil
}

func (a *Agent) reportRuntimeDestroyed(ctx context.Context, rv api.RuntimeVersion) {
	if _, err := a.client.call(ctx, http.MethodPost, "/internal/runtime-versions/"+rv.ID+"/status", map[string]any{"destroyed": true}, nil); err != nil {
		a.log.Warn("reporting destroyed runtime version", "error", err)
	}
}

func (a *Agent) reportRuntime(ctx context.Context, rv api.RuntimeVersion, status string) {
	body := map[string]any{"status": status}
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
