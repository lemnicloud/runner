package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"angelcloud/backend/api"
)

// Host paths for one cell. The private dir is on tmpfs (/var/run/angel), so environment
// variables, which include secrets, never touch ZFS. It is mounted at /var/run inside the
// jail; regular files remain readable by root only, while the directory is searchable by svc.
// It also contains the runner-owned syslog socket exposed as /var/run/log in the jail.
func privateDir(id string) string           { return "/var/run/angel/" + id }
func (a *Agent) logDir(id string) string    { return filepath.Join(a.cfg.CellLogDir, id) }
func (a *Agent) confPath(id string) string  { return filepath.Join(a.cfg.JailConfDir, id+".conf") }
func (a *Agent) fstabPath(id string) string { return filepath.Join(a.cfg.JailConfDir, id+".fstab") }

// Every start of a cell's jail is a new generation with its own jail name and dataset,
// so a restart never waits for the previous jail to finish dying.
func jailName(id string, gen int) string { return fmt.Sprintf("c%sg%d", id, gen) }
func epair(index int) string             { return fmt.Sprintf("aj%d", index) }

func (a *Agent) jailDataset(id string, gen int) string {
	return fmt.Sprintf("%s/jails/%s-g%d", a.cfg.ZFSPrefix, id, gen)
}

// addresses returns the host and jail sides of a cell's /31.
func addresses(subnet string, index int) (host, jail string) {
	prefix := strings.TrimSuffix(subnet, ".0/24")
	return fmt.Sprintf("%s.%d", prefix, index*2), fmt.Sprintf("%s.%d", prefix, index*2+1)
}

func (a *Agent) reconcileCells(ctx context.Context, snap *api.WatchResponse) {
	a.collectGarbage()
	runtimes := map[string]api.RuntimeVersion{}
	for _, rv := range snap.Runtimes {
		runtimes[rv.ID] = rv
	}
	wanted := map[string]bool{}

	// Every cell to run gets its address before anything starts, so private DNS can answer
	// a new cell from its first query, and drops retired cells before they stop.
	for _, cell := range snap.Cells {
		if cell.DesiredState == "running" {
			wanted[cell.ID] = true
			if a.state.Cells[cell.ID] == nil {
				if index, ok := a.state.freeIndex(); ok {
					a.state.Cells[cell.ID] = &localCell{Index: index, Service: cell.ServiceID}
				}
			}
		}
	}
	a.reconcileDNS(snap)

	for _, cell := range snap.Cells {
		if cell.DesiredState != "running" {
			continue
		}
		rv, ok := runtimes[cell.RuntimeVersion]
		if !ok || (cell.CommitSHA == "" && !cell.Application) {
			continue // the runtime or the checkout isn't ready yet (applications have no checkout)
		}
		if _, snapshot := a.templateDataset(rv); !zfsExists(snapshot) {
			continue
		}
		// One legacy cell is restarted onto the socket at a time. An unresolved migration
		// only holds back other running legacy cells: new and dead cells still start.
		if err := a.ensureCell(snap, cell, rv, !a.state.logMigrationPending()); err != nil {
			a.log.Error("cell failed", "service", cell.ServiceName, "cell", cell.ID, "error", err)
			// The details are for operators, except the few the service's owner can act on.
			reason := "The cell couldn't be started. If this keeps happening, contact your administrator."
			var ce *cellError
			if errors.As(err, &ce) {
				reason = ce.msg
			}
			a.reportCell(ctx, cell.ID, api.CellStatus{ActualState: "failed", LastExitReason: reason})
			continue
		}
		lc := a.state.Cells[cell.ID]
		_, jailIP := addresses(snap.Runner.JailSubnet, lc.Index)
		status := api.CellStatus{ActualState: "starting", IP: jailIP}
		// A web cell is ready once it accepts connections on its port; a just-started one
		// usually does within moments, so wait briefly rather than until the next pass.
		// A worker has no port: it's ready once its process has stayed up for a few seconds.
		ready := false
		if cell.Port > 0 {
			ready = waitHealthy(jailIP, cell.Port, 5*time.Second)
		} else {
			ready = a.processUp(cell.ID, lc, 3*time.Second)
		}
		if ready {
			status.ActualState, status.Ready = "running", true
			if lc.LogMigrationPending {
				finishLogMigration(lc, a.logDir(cell.ID))
			}
		}
		a.reportCell(ctx, cell.ID, status)
	}

	// Any cell here that isn't wanted any more (stopped, deleted or moved) is removed.
	for id := range a.state.Cells {
		if wanted[id] {
			continue
		}
		if err := a.destroyCell(id); err != nil {
			a.log.Error("destroying cell", "cell", id, "error", err)
			continue
		}
		a.reportStopped(ctx, snap, id)
	}
	// Cells stopped before they ever started here.
	for _, cell := range snap.Cells {
		if cell.DesiredState == "stopped" && a.state.Cells[cell.ID] == nil {
			a.reportStopped(ctx, snap, cell.ID)
		}
	}
	a.collectBridges()
}

func (a *Agent) reportStopped(ctx context.Context, snap *api.WatchResponse, id string) {
	for _, cell := range snap.Cells {
		if cell.ID == id {
			a.reportCell(ctx, id, api.CellStatus{ActualState: "stopped"})
		}
	}
}

// ensureCell starts a cell's jail if it isn't running. A cell's release and environment
// never change (new ones mean new cells), so a running cell is left alone, except that a
// running legacy cell is restarted onto socket log capture when migrate is true.
func (a *Agent) ensureCell(snap *api.WatchResponse, cell api.Cell, rv api.RuntimeVersion, migrate bool) error {
	lc := a.state.Cells[cell.ID]
	if lc == nil {
		index, ok := a.state.freeIndex()
		if !ok {
			return fmt.Errorf("no free cell addresses on this runner")
		}
		lc = &localCell{Index: index, Service: cell.ServiceID}
		a.state.Cells[cell.ID] = lc
	}
	// Searchable by the service user, so libc can reach /var/run/log. The directory remains
	// root-owned and its environment and scripts remain 0600.
	if err := os.MkdirAll(privateDir(cell.ID), 0o711); err != nil {
		return err
	}
	if err := os.Chmod(privateDir(cell.ID), 0o711); err != nil {
		return err
	}
	if err := a.logs.ensureSocket(cell, snap.Runner.ID); err != nil {
		return err
	}
	if lc.Generation > 0 && jailRunning(jailName(cell.ID, lc.Generation)) {
		if !migrate || !needsLogMigration(lc) {
			return nil
		}
		// A legacy jail still writes files. Restart it once onto the socket capture path.
		if err := a.stopCell(cell.ID); err != nil {
			return err
		}
		beginLogMigration(lc)
	}
	if lc.Generation > 0 && jailRunning(jailName(cell.ID, lc.Generation)) {
		return nil
	}
	if lc.Generation > 0 {
		// The jail died (or the host restarted): start a new generation.
		if err := a.stopCell(cell.ID); err != nil {
			return err
		}
	}
	// A fresh jail always reports again, even if its status looks like the last one sent.
	delete(a.reported, cell.ID)
	if err := a.startCell(snap, cell, rv, lc); err != nil {
		return err
	}
	a.log.Info("cell started", "service", cell.ServiceName, "cell", cell.ID, "slot", cell.Slot, "commit", short(cell.CommitSHA))
	return nil
}

func needsLogMigration(lc *localCell) bool {
	return lc.LogCaptureVersion == 0 && !lc.LogMigrationPending
}

func beginLogMigration(lc *localCell) { lc.LogMigrationPending = true }

func finishLogMigration(lc *localCell, legacyDir string) {
	lc.LogCaptureVersion = 1
	lc.LogMigrationPending = false
	_ = os.RemoveAll(legacyDir)
}

func (a *Agent) startCell(snap *api.WatchResponse, cell api.Cell, rv api.RuntimeVersion, lc *localCell) error {
	lc.Generation++
	id, name := cell.ID, jailName(cell.ID, lc.Generation)
	hostIP, jailIP := addresses(snap.Runner.JailSubnet, lc.Index)
	ep := epair(lc.Index)
	_, templateSnap := a.templateDataset(rv)

	// Root: a read-only clone of the runtime template.
	ds := a.jailDataset(id, lc.Generation)
	if parent := a.cfg.ZFSPrefix + "/jails"; !zfsExists(parent) {
		if _, err := run("zfs", "create", "-p", parent); err != nil {
			return err
		}
	}
	if _, err := run("zfs", "clone", "-o", "readonly=on", templateSnap, ds); err != nil {
		return err
	}
	root, err := zfsMountpoint(ds)
	if err != nil {
		return err
	}
	// An application has no checkout: its /srv is an empty dataset, there for its volumes.
	if repoDS := a.repoDataset(cell.ServiceID); cell.Application && !zfsExists(repoDS) {
		if _, err := run("zfs", "create", "-p", repoDS); err != nil {
			return err
		}
	}
	repo, err := zfsMountpoint(a.repoDataset(cell.ServiceID))
	if err != nil {
		return fmt.Errorf("service repository: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.confPath(id)), 0o700); err != nil {
		return err
	}
	// Searchable by the service user, so it can read /var/run/ld-elf.so.hints.
	// The env file in here stays root-only (0600).
	if err := os.MkdirAll(privateDir(id), 0o711); err != nil {
		return err
	}
	if err := os.Chmod(privateDir(id), 0o711); err != nil {
		return err
	}

	// The process's environment, as an env file only root can read. start.sh loads it and
	// hands it to the process; the platform's account variables always win.
	env := map[string]string{}
	for k, v := range cell.Env {
		env[k] = v
	}
	for k, v := range map[string]string{"HOME": "/home/svc", "USER": "svc", "LOGNAME": "svc", "SHELL": "/bin/sh", "PATH": "/usr/local/bin:/usr/bin:/bin"} {
		env[k] = v
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var envFile strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&envFile, "export %s=%s\n", k, shellQuote(env[k]))
	}

	command := "cd " + shellQuote("/srv/"+strings.TrimPrefix(cell.RootDir, "/")) + " && exec " + cell.Entrypoint
	// The network interface has the cell's address and no route beyond the network's range.
	networkUp, networkConf := "", ""
	if n := cell.Network; n != nil {
		networkUp = fmt.Sprintf("ifconfig %sb inet %s/%d mtu %d up", netEpair(lc.Index), n.Address, n.Bits, networkMTU)
		networkConf = fmt.Sprintf("\tvnet.interface += \"%sb\";\n\texec.poststop += \"/sbin/ifconfig %sa destroy\";\n", netEpair(lc.Index), netEpair(lc.Index))
	}
	files := map[string]string{
		"env": envFile.String(),
		"start.sh": strings.Join([]string{
			"set -e",
			"ifconfig lo0 inet 127.0.0.1/8 up",
			fmt.Sprintf("ifconfig %sb inet %s/31 up", ep, jailIP),
			"route -q add default " + hostIP,
			networkUp,
			ldconfigScript,
			"unset TERM",
			". /var/run/env",
			"exec /usr/sbin/daemon -f -r -R 2 -S -m 3 -l local0 -s info -T angel-workload -u svc -t cell-" + id +
				" -P /var/run/svc.pid -p /var/run/svc.child.pid" +
				" /bin/sh -c " + shellQuote(command),
		}, "\n") + "\n",
		"stop.sh": `pid=$(cat /var/run/svc.pid 2>/dev/null) || exit 0
kill -TERM "$pid" 2>/dev/null || exit 0
i=0
while kill -0 "$pid" 2>/dev/null && [ $i -lt 25 ]; do sleep 1; i=$((i + 1)); done
`,
	}
	for f, body := range files {
		if err := os.WriteFile(filepath.Join(privateDir(id), f), []byte(body), 0o600); err != nil {
			return err
		}
	}

	var rctlScript strings.Builder
	for _, r := range rctlRules(cell.PlacedResources) {
		fmt.Fprintf(&rctlScript, "rctl -a jail:%s:%s\n", name, r)
	}
	rctlPath := filepath.Join(filepath.Dir(a.confPath(id)), id+".rctl")
	if err := os.WriteFile(rctlPath, []byte(rctlScript.String()), 0o700); err != nil {
		return err
	}

	// /srv first, then the volumes on top of it, then the private tmpfs directory.
	volumes, err := a.volumeMounts(cell, repo, root)
	if err != nil {
		return err
	}
	fstab := fmt.Sprintf("%s\t%s/srv\tnullfs\tro\t0\t0\n%s%s\t%s/var/run\tnullfs\trw\t0\t0\n",
		repo, root, volumes, privateDir(id), root)
	if err := os.WriteFile(a.fstabPath(id), []byte(fstab), 0o600); err != nil {
		return err
	}

	conf := fmt.Sprintf(`%s {
	path = "%s";
	host.hostname = "%s";
	persist;
	vnet;
	vnet.interface = "%sb";
	mount.devfs;
	devfs_ruleset = 10;
	mount.fstab = "%s";
	enforce_statfs = 2;
	securelevel = 2;
	children.max = 0;
	allow.set_hostname = 0; allow.raw_sockets = 0; allow.mount = 0; allow.chflags = 0;
	allow.mlock = 0; allow.socket_af = 0; allow.reserved_ports = 0; allow.read_msgbuf = 0;
	allow.unprivileged_proc_debug = 0;
	sysvmsg = new; sysvsem = new; sysvshm = new;
	exec.clean;
	exec.created = "/bin/sh %s";
	exec.start = "/bin/sh /var/run/start.sh";
	exec.stop = "/bin/sh /var/run/stop.sh";
	stop.timeout = 30;
	exec.poststop = "/sbin/ifconfig %sa destroy";
%s
}
`, name, root, cell.ServiceName, ep, a.fstabPath(id), rctlPath, ep, networkConf)
	if err := os.WriteFile(a.confPath(id), []byte(conf), 0o600); err != nil {
		return err
	}

	up, down := netBandwidth(cell.PlacedResources)
	if err := platformLink(snap.Runner.JailSubnet, lc.Index, name, cell.Port, up, down); err != nil {
		return err
	}
	if cell.Network != nil {
		if err := attachNetwork(lc.Index, cell.Network); err != nil {
			return err
		}
	}

	if _, err := run("jail", "-f", a.confPath(id), "-c", name); err != nil {
		return err
	}
	lc.StartedAt = time.Now()
	if !lc.LogMigrationPending {
		lc.LogCaptureVersion = 1
	}
	return nil
}

// rctlRules turns a cell's (or build's) placed resources into rctl rules for its jail.
func rctlRules(raw json.RawMessage) []string {
	var placed struct {
		CPU          float64 `json:"cpu"`
		MemoryMB     int     `json:"memory_mb"`
		MaxProcesses int     `json:"max_processes"`
		MaxOpenFiles int     `json:"max_open_files"`
		ReadMBps     int     `json:"disk_read_mbps"`
		WriteMBps    int     `json:"disk_write_mbps"`
	}
	_ = json.Unmarshal(raw, &placed)
	var rctl []string
	if placed.CPU > 0 {
		rctl = append(rctl, fmt.Sprintf("pcpu:deny=%d", int(placed.CPU*100)))
	}
	if placed.MemoryMB > 0 {
		// The hard cap kills the process that crosses it; nothing is paged out by the cap itself.
		rctl = append(rctl, fmt.Sprintf("memoryuse:sigkill=%dM", placed.MemoryMB), fmt.Sprintf("memoryuse:devctl=%dM", placed.MemoryMB*9/10))
	}
	if placed.MaxProcesses > 0 {
		rctl = append(rctl, fmt.Sprintf("maxproc:deny=%d", placed.MaxProcesses))
	}
	if placed.MaxOpenFiles > 0 {
		rctl = append(rctl, fmt.Sprintf("openfiles:deny=%d", placed.MaxOpenFiles))
	}
	// Disk I/O can only be throttled: a jail over its rate sleeps a little. On ZFS, reads count
	// only when they go to disk (ARC hits are free) and writes as they're written. No IOPS
	// limits: readiops doesn't hold ZFS reads back, and writeiops counts write calls (log
	// lines included), not disk operations. Measured on the dev VM, volumes included.
	if placed.ReadMBps > 0 {
		rctl = append(rctl, fmt.Sprintf("readbps:throttle=%dm", placed.ReadMBps))
	}
	if placed.WriteMBps > 0 {
		rctl = append(rctl, fmt.Sprintf("writebps:throttle=%dm", placed.WriteMBps))
	}
	return append(rctl, "coredumpsize:deny=0")
}

// platformLink gives a jail its routed /31 on the platform network: an epair whose host
// side is in the "angel" group. pf's main ruleset holds the shared policy; the jail's anchor
// only lets it out, and the edge (the host) in to its port when it has one. upMbit and
// downMbit are the tier's hard caps in Mbit/s; 0 is unlimited. When either is set, the
// anchor sends that traffic through the jail's dummynet pipes. Private networks are a
// different interface and aren't capped.
func platformLink(subnet string, index int, jail string, port, upMbit, downMbit int) error {
	ep := epair(index)
	hostIP, jailIP := addresses(subnet, index)
	if _, err := run("ifconfig", ep+"a"); err == nil {
		_, _ = run("ifconfig", ep+"a", "destroy")
	}
	created, err := run("ifconfig", "epair", "create")
	if err != nil {
		return err
	}
	a1 := strings.TrimSpace(created)
	if _, err := run("ifconfig", a1, "name", ep+"a"); err != nil {
		return err
	}
	if _, err := run("ifconfig", strings.TrimSuffix(a1, "a")+"b", "name", ep+"b"); err != nil {
		return err
	}
	if _, err := run("ifconfig", ep+"a", "inet", hostIP+"/31", "group", "angel", "up"); err != nil {
		return err
	}
	upPipe, downPipe := 0, 0
	if upMbit > 0 || downMbit > 0 {
		if err := configurePipes(index, upMbit, downMbit); err != nil {
			return err
		}
		upPipe, downPipe = pipesFor(index)
	}
	if _, err := runInput(anchorRules(ep, hostIP, jailIP, port, upPipe, downPipe), "pfctl", "-a", "angel/"+jail, "-f", "-"); err != nil {
		if upPipe > 0 {
			deletePipes(index)
		}
		return err
	}
	return nil
}

// stopCell removes a cell's current jail but keeps its address. Its dataset is destroyed
// now if possible, otherwise later: a removed VNET jail lingers as "dying" while its TCP
// connections time out (about a minute), keeping the dataset busy.
func (a *Agent) stopCell(id string) error {
	lc := a.state.Cells[id]
	if lc == nil || lc.Generation == 0 {
		return nil
	}
	name := jailName(id, lc.Generation)
	if jailRunning(name) {
		if _, err := run("jail", "-f", a.confPath(id), "-r", name); err != nil {
			return err
		}
	}
	_, _ = run("rctl", "-r", "jail:"+name)
	_, _ = run("pfctl", "-a", "angel/"+name, "-F", "rules")
	deletePipes(lc.Index)
	_, _ = run("ifconfig", epair(lc.Index)+"a", "destroy")
	_, _ = run("ifconfig", netEpair(lc.Index)+"a", "destroy") // its network interface, if any
	if ds := a.jailDataset(id, lc.Generation); zfsExists(ds) {
		a.state.Garbage = append(a.state.Garbage, ds)
	}
	a.collectGarbage()
	return nil
}

// collectGarbage destroys the datasets of old jails that have finished dying.
func (a *Agent) collectGarbage() {
	var left []string
	for _, ds := range a.state.Garbage {
		if zfsExists(ds) {
			if _, err := run("zfs", "destroy", ds); err != nil {
				left = append(left, ds)
			}
		}
	}
	a.state.Garbage = left
}

func (a *Agent) destroyCell(id string) error {
	if err := a.stopCell(id); err != nil {
		return err
	}
	a.logs.removeSocket(id)
	_ = os.RemoveAll(privateDir(id))
	_ = os.RemoveAll(a.logDir(id))
	_ = os.Remove(a.confPath(id))
	_ = os.Remove(a.fstabPath(id))
	_ = os.Remove(filepath.Join(filepath.Dir(a.confPath(id)), id+".rctl"))
	delete(a.state.Cells, id)
	delete(a.reported, id)
	a.log.Info("cell removed", "cell", id)
	return nil
}

// processUp reports whether a cell's entrypoint process is running and has been for at
// least the given time since the jail started.
func (a *Agent) processUp(id string, lc *localCell, stable time.Duration) bool {
	if lc.StartedAt.IsZero() {
		return false
	}
	if wait := stable - time.Since(lc.StartedAt); wait > 0 {
		time.Sleep(wait)
	}
	_, err := run("jexec", jailName(id, lc.Generation), "/bin/sh", "-c", "kill -0 $(cat /var/run/svc.child.pid)")
	return err == nil
}

func waitHealthy(ip string, port int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if healthy(ip, port) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func healthy(ip string, port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ip, port), 2*time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// reportCell sends a cell's status when it changed since the last report.
func (a *Agent) reportCell(ctx context.Context, id string, s api.CellStatus) {
	if prev, ok := a.reported[id]; ok && prev == s {
		return
	}
	a.reported[id] = s
	a.report(ctx, "/internal/cells/"+id+"/status", s)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
