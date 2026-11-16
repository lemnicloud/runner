package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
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

// reconcileRuntimes starts at most one template build. The build runs outside
// a.mu, so heartbeats, cells, and deploys keep moving while packages install.
func (a *Agent) reconcileRuntimes(ctx context.Context, snap *api.WatchResponse) {
	seen := map[string]bool{}
	for _, rv := range snap.Runtimes {
		seen[rv.ID] = true
		ds, snapshot := a.templateDataset(rv)
		_, failed := a.runtimeBuildFailed[rv.ID]
		switch runtimePass(rv, failed, zfsExists(snapshot), a.parentSnapshotLocal(rv)) {
		case "retire", "skip", "wait":
			continue
		case "cleanup":
			a.destroyFailedRuntime(rv.ID, ds)
			continue
		case "ready":
			a.reportRuntime(ctx, rv, "ready")
			continue
		}
		if a.runtimeBuilding != "" {
			continue
		}
		a.runtimeBuilding = rv.ID
		a.log.Info("building runtime version", "runtime", rv.Runtime, "version", rv.Version)
		go a.finishRuntimeBuild(ctx, snap.Runner.ID, rv)
	}
	for id, ds := range a.runtimeBuildFailed {
		if seen[id] {
			continue
		}
		if a.destroyFailedRuntime(id, ds) {
			delete(a.runtimeBuildFailed, id)
		}
	}
	a.destroyRetiredRuntimes(ctx, snap)
}

// finishRuntimeBuild runs one template build and reports the result. It does not
// hold a.mu while packages install. A shutdown leaves the version building so the
// next start can retry it.
func (a *Agent) finishRuntimeBuild(ctx context.Context, runnerID string, rv api.RuntimeVersion) {
	err := a.buildTemplate(ctx, runnerID, rv)
	ds, _ := a.templateDataset(rv)
	if err != nil && ctx.Err() == nil {
		a.log.Error("runtime build failed", "runtime", rv.Runtime, "version", rv.Version, "runtime_version", rv.ID, "error", err)
		a.destroyFailedRuntime(rv.ID, ds)
	}
	a.mu.Lock()
	if a.runtimeBuilding == rv.ID {
		a.runtimeBuilding = ""
	}
	reportFail := false
	if err != nil {
		if ctx.Err() == nil {
			if a.runtimeBuildFailed == nil {
				a.runtimeBuildFailed = map[string]string{}
			}
			a.runtimeBuildFailed[rv.ID] = ds
			reportFail = true
		}
		a.mu.Unlock()
		if reportFail {
			a.reportRuntime(ctx, rv, "failed")
		}
		return
	}
	delete(a.runtimeBuildFailed, rv.ID)
	a.mu.Unlock()
	a.reportRuntime(ctx, rv, "ready")
	a.log.Info("runtime version ready", "runtime", rv.Runtime, "version", rv.Version)
}

// runtimePass chooses what to do with one runtime version on this pass.
// A version this process already failed is not built again. The snapshot can
// still say queued or building until that report is applied.
func runtimePass(rv api.RuntimeVersion, failed, snapshotExists, parentLocal bool) string {
	if rv.Status == "retired" {
		return "retire"
	}
	if failed {
		return "cleanup"
	}
	if snapshotExists {
		if rv.Status == "ready" {
			return "skip"
		}
		return "ready"
	}
	if rv.Status == "ready" {
		return "skip"
	}
	if runtimeDatasetAction(rv, parentLocal) == "wait" {
		return "wait"
	}
	return "build"
}

// destroyFailedRuntime removes a failed build's dataset. It reports true when nothing is left.
func (a *Agent) destroyFailedRuntime(id, ds string) bool {
	if ds == "" || !zfsExists(ds) {
		return true
	}
	if _, err := run("zfs", "destroy", "-r", ds); err != nil {
		a.log.Error("removing a failed runtime build", "runtime_version", id, "error", err)
		return false
	}
	return true
}

// runtimeDatasetAction is how a queued or building version gets its dataset.
// A child waits until the parent snapshot is on this machine.
func runtimeDatasetAction(rv api.RuntimeVersion, parentLocal bool) string {
	if rv.HasParent && (rv.ParentSnapshot == "" || !parentLocal) {
		return "wait"
	}
	if rv.HasParent {
		return "clone"
	}
	return "create"
}

// parentSnapshotLocal reports whether this runner can clone the child's parent.
func (a *Agent) parentSnapshotLocal(rv api.RuntimeVersion) bool {
	if rv.ParentSnapshot == "" {
		return false
	}
	return zfsExists(a.zfsName(rv.ParentSnapshot))
}

func (a *Agent) zfsName(ref string) string {
	if a.cfg != nil && a.cfg.ZFSPrefix != "" && !strings.HasPrefix(ref, a.cfg.ZFSPrefix+"/") {
		return a.cfg.ZFSPrefix + "/" + ref
	}
	return ref
}

// destroyRetiredRuntimes removes retired templates, children before the bases they clone.
// A parent that still has a clone in this snapshot is left alone, so the destroy is not logged
// as a failure on every pass.
func (a *Agent) destroyRetiredRuntimes(ctx context.Context, snap *api.WatchResponse) {
	blocked := map[string]int{}
	retired := map[string]api.RuntimeVersion{}
	for _, rv := range snap.Runtimes {
		if rv.ParentVersion != "" {
			blocked[rv.ParentVersion]++
		}
		if rv.Status == "retired" {
			retired[rv.ID] = rv
		}
	}
	for len(retired) > 0 {
		var ready []api.RuntimeVersion
		for _, rv := range retired {
			if blocked[rv.ID] == 0 {
				ready = append(ready, rv)
			}
		}
		if len(ready) == 0 {
			return
		}
		for _, rv := range ready {
			delete(retired, rv.ID)
			ds, _ := a.templateDataset(rv)
			if zfsExists(ds) {
				if _, err := run("zfs", "destroy", "-r", ds); err != nil {
					a.log.Error("destroying runtime version", "runtime", rv.Runtime, "version", rv.Version, "error", err)
					continue
				}
				a.log.Info("runtime version destroyed", "runtime", rv.Runtime, "version", rv.Version)
			}
			if rv.ParentVersion != "" && blocked[rv.ParentVersion] > 0 {
				blocked[rv.ParentVersion]--
			}
			// Another runner in the pool may still have a copy. The one that built it
			// reports once its dataset is gone, and the record is removed then.
			if rv.BuiltBy != "" && rv.BuiltBy != snap.Runner.ID {
				continue
			}
			a.reportRuntimeDestroyed(ctx, rv)
		}
	}
}

func (a *Agent) buildTemplate(ctx context.Context, runnerID string, rv api.RuntimeVersion) (buildErr error) {
	// Account 0 is the operator tenant. Runtime shell scripts and child output
	// are visible in this internal build log; installed file contents are omitted.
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
		if len(base) == 0 && !rv.HasParent {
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
		if rv.HasParent {
			origin := a.zfsName(rv.ParentSnapshot)
			// zfs clone does not create missing parents. The first child version of a
			// runtime has no templates/<runtime> dataset yet.
			parent := path.Dir(ds)
			if !zfsExists(parent) {
				emit("Creating parent dataset " + parent)
				if err := step("zfs", "create", "-p", parent); err != nil {
					return err
				}
			}
			emit("Cloning parent snapshot " + origin)
			if err := step("zfs", "clone", origin, ds); err != nil {
				return err
			}
		} else if err := step("zfs", "create", "-p", ds); err != nil {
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
	// The clone or the empty dataset exists. Record which parent it came from
	// before the rest of the build, including when a later step fails.
	a.reportRuntime(ctx, rv, "building")
	var pkg []string
	if err := progress.stage("Detect host ABI and OS version", func() error {
		var abi, osv string
		if rv.FreeBSDRelease != "" {
			arch, err := a.runCapture(meta, "uname", "-p")
			if err != nil {
				return err
			}
			target, err := freebsdTarget(rv.FreeBSDRelease, strings.TrimSpace(arch))
			if err != nil {
				return err
			}
			kernelRaw, err := a.runCapture(meta, "uname", "-K")
			if err != nil {
				return err
			}
			kernel, err := strconv.Atoi(strings.TrimSpace(kernelRaw))
			if err != nil {
				return fmt.Errorf("kernel version %q: %w", strings.TrimSpace(kernelRaw), err)
			}
			if target.OSVersion > kernel {
				return fmt.Errorf("FreeBSD %s needs kernel %d, this host is %d", rv.FreeBSDRelease, target.OSVersion, kernel)
			}
			abi, osv = target.ABI, strconv.Itoa(target.OSVersion)
		} else {
			var err error
			abi, err = a.runCapture(meta, "pkg", "config", "abi")
			if err != nil {
				return err
			}
			osv, err = a.runCapture(meta, "uname", "-U")
			if err != nil {
				return err
			}
			abi, osv = strings.TrimSpace(abi), strings.TrimSpace(osv)
			if abi == "" || osv == "" {
				return fmt.Errorf("empty host ABI or OS version")
			}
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
		if len(base) == 0 {
			emit("Skipped: the parent already provides the FreeBSD base")
			return nil
		}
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
	if err := progress.stage("Create service account and template directories", func() error {
		want := rv.ServiceUser
		if want == "" {
			want = "svc"
		}
		if err := a.ensureServiceAccount(meta, root, want); err != nil {
			return err
		}
		if rv.HasParent {
			emit("Skipped shared directories: cloned from the parent")
			return nil
		}
		for _, dir := range []string{"srv", "var/run", "tmp", "var/tmp"} {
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
	if err := progress.stage("Audit installed packages", func() error {
		audit := a.auditPackages(meta, root)
		removeFetchedVulnDB(root)
		return writeRuntimeAudit(root, audit)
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

// runtimeAdvisory is one package pkg audit reported.
type runtimeAdvisory struct {
	Package string `json:"package"`
	Summary string `json:"summary,omitempty"`
	CVE     string `json:"cve,omitempty"`
	URL     string `json:"url,omitempty"`
}

// runtimeAudit is the object stored on runtime_versions.audit.
// Advisories do not fail the build. A fetch failure is recorded and the version still publishes.
type runtimeAudit struct {
	Vulnerable []runtimeAdvisory `json:"vulnerable"`
	Error      string            `json:"error,omitempty"`
}

// auditPackages runs pkg audit -F. Exit 0 and exit 1 are a finished audit.
// Any other failure is stored on the result so a missing advisory list does not fail the build.
func (a *Agent) auditPackages(meta buildLogMeta, root string) runtimeAudit {
	meta.CommandLabel = "package audit"
	out, err := a.runCapture(meta, "pkg", "--rootdir", root, "audit", "-F")
	result := runtimeAuditResult(out, err)
	if a.logs == nil {
		return result
	}
	switch {
	case result.Error != "":
		a.logs.writeText(meta, "Package audit could not be completed. The version will still be published.")
	case len(result.Vulnerable) == 0:
		a.logs.writeText(meta, "Package audit: no vulnerable packages")
	default:
		a.logs.writeText(meta, fmt.Sprintf("Package audit: %d vulnerable packages. The version will still be published.", len(result.Vulnerable)))
	}
	return result
}

// runtimeAuditResult turns pkg audit output into the record stored on the version.
// Exit 1 means pkg found advisories. A missing command or a failed fetch sets Error.
func runtimeAuditResult(output string, err error) runtimeAudit {
	code, ok := commandExitCode(err)
	if err == nil || (ok && code == 1) {
		return parsePkgAudit(output)
	}
	result := parsePkgAudit(output)
	result.Error = err.Error()
	return result
}

// parsePkgAudit reads the text pkg audit prints. Fetch progress and a clean summary are ignored.
func parsePkgAudit(output string) runtimeAudit {
	var current *runtimeAdvisory
	var items []runtimeAdvisory
	flush := func() {
		if current == nil {
			return
		}
		items = append(items, *current)
		current = nil
	}
	for _, line := range strings.Split(output, "\n") {
		field := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if name, ok := strings.CutSuffix(field, " is vulnerable:"); ok && name != "" && !strings.Contains(name, " ") {
			flush()
			current = &runtimeAdvisory{Package: name}
			continue
		}
		if current == nil || field == "" {
			continue
		}
		switch {
		case strings.HasPrefix(field, "CVE:"):
			cve := strings.TrimSpace(strings.TrimPrefix(field, "CVE:"))
			if cve == "" {
				continue
			}
			if current.CVE == "" {
				current.CVE = cve
			} else {
				current.CVE += ", " + cve
			}
		case strings.HasPrefix(field, "WWW:"):
			current.URL = strings.TrimSpace(strings.TrimPrefix(field, "WWW:"))
		default:
			if current.Summary == "" {
				current.Summary = field
			}
		}
	}
	flush()
	if items == nil {
		items = []runtimeAdvisory{}
	}
	return runtimeAudit{Vulnerable: items}
}

// removeFetchedVulnDB drops the advisory database pkg audit -F wrote into the template.
// The result lives on the version record. local.sqlite stays.
func removeFetchedVulnDB(root string) {
	if !filepath.IsAbs(root) {
		return
	}
	for _, name := range []string{"vuln.xml", "vuln.xml.zst", "vuln.xml.xz"} {
		_ = os.Remove(filepath.Join(root, "var/db/pkg", name))
	}
}

// writeRuntimeAudit stores the audit inside the template so a later ready report can read it
// after the in-memory build result is gone. Symlinks are refused, the same rule as the build cache.
func writeRuntimeAudit(root string, audit runtimeAudit) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("audit root is not absolute")
	}
	if audit.Vulnerable == nil {
		audit.Vulnerable = []runtimeAdvisory{}
	}
	dir := root
	for _, seg := range []string{"var", "db", "angel"} {
		dir = filepath.Join(dir, seg)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := os.Mkdir(dir, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&os.ModeSymlink != 0:
			return fmt.Errorf("refusing to write the package audit through a symlink")
		case !fi.IsDir():
			return fmt.Errorf("refusing to write the package audit onto a file")
		}
	}
	body, err := json.Marshal(audit)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "audit.json"), append(body, '\n'), 0o644)
}

// readRuntimeAudit loads the audit written before the template was published.
func readRuntimeAudit(root string) (runtimeAudit, bool) {
	if !filepath.IsAbs(root) {
		return runtimeAudit{}, false
	}
	body, err := os.ReadFile(filepath.Join(root, "var/db/angel/audit.json"))
	if err != nil {
		return runtimeAudit{}, false
	}
	var audit runtimeAudit
	if json.Unmarshal(body, &audit) != nil {
		return runtimeAudit{}, false
	}
	if audit.Vulnerable == nil {
		audit.Vulnerable = []runtimeAdvisory{}
	}
	return audit, true
}

func (a *Agent) reportRuntimeDestroyed(ctx context.Context, rv api.RuntimeVersion) {
	a.report(ctx, "/internal/runtime-versions/"+rv.ID+"/status", map[string]any{"destroyed": true})
}

func (a *Agent) reportRuntime(ctx context.Context, rv api.RuntimeVersion, status string) {
	body := map[string]any{"status": status}
	if status == "ready" {
		ds, _ := a.templateDataset(rv)
		root, _ := zfsMountpoint(ds)
		fv, _ := run("chroot", root, "/bin/freebsd-version", "-u")
		size, _ := run("zfs", "get", "-Hp", "-o", "value", "used", ds)
		referenced, _ := run("zfs", "get", "-Hp", "-o", "value", "referenced", ds)
		pkgs, _ := run("pkg", "--rootdir", root, "query", "%n-%v")
		body["freebsd_version"] = strings.TrimSpace(fv)
		if rv.FreeBSDRelease != "" {
			if n, err := freebsdOSVersion(rv.FreeBSDRelease); err == nil {
				body["osversion"] = n
			}
		} else {
			osv, _ := run("uname", "-U")
			body["osversion"] = atoi(osv)
		}
		body["size_bytes"] = atoi(size)
		body["total_bytes"] = atoi(referenced)
		body["packages"] = strings.Fields(pkgs)
		if audit, ok := readRuntimeAudit(root); ok {
			body["audit"] = audit
		}
	}
	if rv.ParentVersion != "" {
		body["parent_version"] = rv.ParentVersion
	}
	a.report(ctx, "/internal/runtime-versions/"+rv.ID+"/status", body)
}

type freebsdPackageTarget struct {
	ABI       string
	OSVersion int
}

func freebsdOSVersion(release string) (int, error) {
	major, minor, ok := splitFreeBSDRelease(release)
	if !ok {
		return 0, fmt.Errorf("freebsd release %q is not <major>.<minor>", release)
	}
	return major*100000 + minor*1000, nil
}

func freebsdTarget(release, arch string) (freebsdPackageTarget, error) {
	osversion, err := freebsdOSVersion(release)
	if err != nil {
		return freebsdPackageTarget{}, err
	}
	if arch == "" {
		return freebsdPackageTarget{}, fmt.Errorf("empty architecture")
	}
	major, _, _ := splitFreeBSDRelease(release)
	return freebsdPackageTarget{ABI: fmt.Sprintf("FreeBSD:%d:%s", major, arch), OSVersion: osversion}, nil
}

func splitFreeBSDRelease(release string) (major, minor int, ok bool) {
	left, right, found := strings.Cut(release, ".")
	if !found || left == "" || right == "" || strings.Contains(right, ".") {
		return 0, 0, false
	}
	var err1, err2 error
	major, err1 = strconv.Atoi(left)
	minor, err2 = strconv.Atoi(right)
	if err1 != nil || err2 != nil || major < 0 || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

type serviceAccountPlan struct {
	create   bool
	oldName  string
	oldGroup string
}

// planServiceAccount decides how to make UID 1000 use want. passwd is master.passwd
// or passwd text. group is /etc/group text. Home stays /home/svc.
func planServiceAccount(passwd, group, want string) (serviceAccountPlan, error) {
	if want == "" {
		want = "svc"
	}
	var current []string
	for _, fields := range colonRows(passwd) {
		if len(fields) < 4 {
			continue
		}
		if fields[0] == want && fields[2] != "1000" {
			return serviceAccountPlan{}, fmt.Errorf("login %s belongs to UID %s", want, fields[2])
		}
		if fields[2] == "1000" {
			current = fields
		}
	}
	if current == nil {
		return serviceAccountPlan{create: true}, nil
	}
	plan := serviceAccountPlan{}
	if current[0] != want {
		plan.oldName = current[0]
	}
	if current[3] == "1000" {
		for _, fields := range colonRows(group) {
			if len(fields) < 3 {
				continue
			}
			if fields[0] == want && fields[2] != "1000" {
				return serviceAccountPlan{}, fmt.Errorf("group %s belongs to GID %s", want, fields[2])
			}
			if fields[2] == "1000" && fields[0] == current[0] && fields[0] != want {
				plan.oldGroup = fields[0]
			}
		}
	}
	return plan, nil
}

func colonRows(text string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rows = append(rows, strings.Split(line, ":"))
	}
	return rows
}

func readAccountFile(root string, names ...string) (string, error) {
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join(root, "etc", name))
		if err == nil {
			return string(b), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", nil
}

func (a *Agent) ensureServiceAccount(meta buildLogMeta, root, want string) error {
	passwd, err := readAccountFile(root, "master.passwd", "passwd")
	if err != nil {
		return err
	}
	group, err := readAccountFile(root, "group")
	if err != nil {
		return err
	}
	plan, err := planServiceAccount(passwd, group, want)
	if err != nil {
		return err
	}
	if plan.create {
		if err := a.runStream(meta, "pw", "-R", root, "useradd", want, "-u", "1000", "-d", "/home/svc", "-s", "/usr/sbin/nologin", "-c", "angelcloud service"); err != nil {
			return err
		}
		return a.runStream(meta, "install", "-d", "-o", "1000", "-g", "1000", filepath.Join(root, "home/svc"))
	}
	if plan.oldName != "" {
		if err := a.runStream(meta, "pw", "-R", root, "usermod", plan.oldName, "-l", want); err != nil {
			return err
		}
	}
	if plan.oldGroup != "" {
		if err := a.runStream(meta, "pw", "-R", root, "groupmod", plan.oldGroup, "-l", want); err != nil {
			return err
		}
	}
	return nil
}
