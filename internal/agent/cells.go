package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/api"
)

// Host paths for one cell. The private dir is on tmpfs (/var/run/angel), so environment
// variables, which include secrets, never touch ZFS. It is mounted at /var/run inside the
// jail. The directory is root-owned and searchable by svc. Its files are root-only, except
// the env file, which svc alone can read: the workload loads it after dropping privileges.
// It also contains the runner-owned syslog socket exposed as /var/run/log in the jail.
func privateDir(id string) string { return "/var/run/angel/" + id }

// scratchRoot is the parent of per-generation scratch tmpfs mounts. It is not the
// /var/run/angel tmpfs, which holds secrets. mode 0700 so only root can walk to a cell's scratch.
const scratchRoot = "/var/run/angel-tmp"

func scratchDir(id string, gen int) string {
	return fmt.Sprintf("%s/%s-g%d", scratchRoot, id, gen)
}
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

	// Start what isn't running, one at a time, then check health all at once: a cell that
	// doesn't answer waits out its timeout alone, not in front of every other tenant's cells.
	var checks []*cellCheck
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
		if lc := a.state.Cells[cell.ID]; lc != nil && lc.Stopping {
			continue // the old jail is still being removed; the pass after the stop starts it fresh
		}
		if err := a.ensureCell(snap, cell, rv); err != nil {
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
		checks = append(checks, &cellCheck{cell: cell, local: lc, ip: jailIP})
	}
	a.runCellChecks(checks)
	for _, c := range checks {
		status := api.CellStatus{ActualState: "starting", IP: c.ip}
		if c.ready {
			status.ActualState, status.Ready = "running", true
		}
		a.reportCell(ctx, c.cell.ID, status)
		if !c.ready && c.cell.Port > 0 && !c.local.probing {
			c.local.probing = true
			go a.watchCellPort(ctx, c.cell.ID, c.ip, c.cell.Port, c.local, c.local.Generation)
		}
	}

	// Any cell here that isn't wanted any more (stopped, deleted or moved) is removed. Removing
	// a jail can take a minute (a process that ignores SIGTERM), so it runs in the background,
	// off a.mu. Until it is gone the cell keeps its entry and address, and isn't started again.
	for id, lc := range a.state.Cells {
		if wanted[id] && !lc.Stopping {
			continue
		}
		if lc.Generation == 0 {
			// Never started here: nothing to stop.
			a.forgetCell(id)
			a.reportStopped(ctx, snap, id)
			continue
		}
		a.beginStop(ctx, snap, id, lc)
	}
	// Cells stopped before they ever started here.
	for _, cell := range snap.Cells {
		if cell.DesiredState == "stopped" && a.state.Cells[cell.ID] == nil {
			a.reportStopped(ctx, snap, cell.ID)
		}
	}
	a.collectBridges()
}

// cellCheckSlots limits how many cells are checked at once.
const cellCheckSlots = 32

type cellCheck struct {
	cell  api.Cell
	local *localCell
	ip    string
	ready bool
}

// runCellChecks fills in each check. A web cell is ready once it accepts connections on its
// port; a just-started one usually does within moments, so wait briefly rather than until the
// next pass. A worker has no port: it's ready once its process has stayed up for a few seconds.
func (a *Agent) runCellChecks(checks []*cellCheck) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, cellCheckSlots)
	for _, c := range checks {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if c.cell.Port > 0 {
				c.ready = healthy(c.ip, c.cell.Port)
			} else {
				c.ready = a.processUp(c.cell.ID, c.local, 3*time.Second)
			}
		}()
	}
	wg.Wait()
}

func (a *Agent) reportStopped(ctx context.Context, snap *api.WatchResponse, id string) {
	a.reportKnownCell(ctx, snap, id, "stopped")
}

// reportKnownCell reports a cell's state when the snapshot still has the cell.
func (a *Agent) reportKnownCell(ctx context.Context, snap *api.WatchResponse, id, actual string) {
	for _, cell := range snap.Cells {
		if cell.ID == id {
			a.reportCell(ctx, id, api.CellStatus{ActualState: actual})
		}
	}
}

// stopSlots limits how many cells' jails are removed at once.
const stopSlots = 16

// beginStop marks a cell as stopping and removes its jail in the background, unless that is
// already under way. The cell stays in the state, so its address is not handed out, and the
// mark is saved, so a restart stops it again. Called with a.mu held.
func (a *Agent) beginStop(ctx context.Context, snap *api.WatchResponse, id string, lc *localCell) {
	if a.stopping[id] {
		return
	}
	if a.stopping == nil {
		a.stopping = map[string]bool{}
	}
	if a.stopSlots == nil {
		a.stopSlots = make(chan struct{}, stopSlots)
	}
	if !lc.Stopping {
		lc.Stopping = true
		a.log.Info("cell stopping", "cell", id)
	}
	if !cellWanted(snap, id) {
		a.reportKnownCell(ctx, snap, id, "stopping")
	}
	a.stopping[id] = true
	a.stops.Add(1)
	go a.runStop(ctx, id, lc.Generation, lc.Index)
}

// runStop removes a stopping cell's jail without a.mu, then forgets the cell and asks for
// another pass, which starts it fresh if it is wanted again. Once it has a slot the removal
// always finishes, even on shutdown: a jail left half removed would leak its addresses.
func (a *Agent) runStop(ctx context.Context, id string, gen, index int) {
	defer a.stops.Done()
	select {
	case a.stopSlots <- struct{}{}:
	case <-ctx.Done():
		// Still marked stopping in the state: the next run stops it.
		a.mu.Lock()
		delete(a.stopping, id)
		a.mu.Unlock()
		return
	}
	remove := a.removeJail
	if a.removeJailFunc != nil {
		remove = a.removeJailFunc
	}
	err := remove(id, gen, index)
	<-a.stopSlots

	a.mu.Lock()
	delete(a.stopping, id)
	if err != nil {
		a.mu.Unlock()
		a.log.Error("stopping cell", "cell", id, "error", err)
		return // still stopping: the next pass tries again
	}
	a.jailRemoved(id, gen)
	a.forgetCell(id)
	if snap := a.snap; snap != nil && !cellWanted(snap, id) {
		a.reportStopped(context.WithoutCancel(ctx), snap, id)
	}
	if err := a.state.save(a.cfg.StateFile); err != nil {
		a.log.Error("saving state", "error", err)
	}
	a.mu.Unlock()
	a.requestReconcile()
}

func cellWanted(snap *api.WatchResponse, id string) bool {
	for _, cell := range snap.Cells {
		if cell.ID == id && cell.DesiredState == "running" {
			return true
		}
	}
	return false
}

// ensureCell starts a cell's jail if it isn't running. A cell's release and environment
// never change (new ones mean new cells), so a running cell is left alone.
func (a *Agent) ensureCell(snap *api.WatchResponse, cell api.Cell, rv api.RuntimeVersion) error {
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
	// root-owned, so nothing in the jail can replace the files in it.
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

func (a *Agent) startCell(snap *api.WatchResponse, cell api.Cell, rv api.RuntimeVersion, lc *localCell) error {
	if err := requireResourceHiding(a.cfg.ResourceView); err != nil {
		return err
	}
	rctlScript, err := jailResourceScript(jailName(cell.ID, lc.Generation+1),
		cell.PlacedResources, a.cfg.ResourceView, &a.cpus)
	if err != nil {
		return err
	}
	defer a.cpus.settle(jailName(cell.ID, lc.Generation+1))
	lc.Generation++
	id, name := cell.ID, jailName(cell.ID, lc.Generation)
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
	repoDS, err := a.cellRepoDataset(cell)
	if err != nil {
		return err
	}
	repo, err := zfsMountpoint(repoDS)
	if errors.Is(err, errNotMounted) {
		return &cellError{"The service's files aren't available yet."}
	}
	if err != nil {
		return fmt.Errorf("service repository: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.confPath(id)), 0o700); err != nil {
		return err
	}
	// Searchable by the service user, so it can read /var/run/ld-elf.so.hints and the env file.
	if err := os.MkdirAll(privateDir(id), 0o711); err != nil {
		return err
	}
	if err := os.Chmod(privateDir(id), 0o711); err != nil {
		return err
	}
	user, home, err := serviceAccount(root)
	if err != nil {
		return err
	}

	// The process's environment, as an env file. The account variables always win. Only the
	// command daemon(8) runs as svc loads it: start.sh is root, and root must never run a
	// program with the service's variables set (LD_PRELOAD would load its code as root).
	command := ". /var/run/env && cd " + shellQuote("/srv/"+strings.TrimPrefix(cell.RootDir, "/")) + " && exec " + cell.Entrypoint
	// The network interface has the cell's address and no route beyond the network's range.
	networkUp, networkConf := "", ""
	if n := cell.Network; n != nil {
		networkUp = fmt.Sprintf("ifconfig %sb inet %s/%d mtu %d up", netEpair(lc.Index), n.Address, n.Bits, networkMTU)
		networkConf = fmt.Sprintf("\tvnet.interface += \"%sb\";\n\texec.poststop += \"/sbin/ifconfig %sa destroy\";\n", netEpair(lc.Index), netEpair(lc.Index))
	}
	netLines, err := jailNetLines(snap.Runner.JailSubnet, lc.Index, a.cfg.IPv6)
	if err != nil {
		return err
	}
	files := map[string]string{
		"start.sh": strings.Join(slices.Concat([]string{"set -e"}, netLines, []string{
			networkUp,
			ldconfigScript,
			"unset TERM",
			"exec /usr/sbin/daemon -f -r -R 2 -S -m 3 -l local0 -s info -T angel-workload -u " + user + " -t cell-" + id +
				" -P /var/run/svc.pid -p /var/run/svc.child.pid" +
				" /bin/sh -c " + shellQuote(command),
		}), "\n") + "\n",
		"stop.sh": `pid=$(cat /var/run/svc.pid 2>/dev/null) || exit 0
kill -TERM "$pid" 2>/dev/null || exit 0
i=0
while kill -0 "$pid" 2>/dev/null && [ $i -lt 25 ]; do sleep 1; i=$((i + 1)); done
`,
	}
	for f, body := range files {
		if err := writeNewFile(filepath.Join(privateDir(id), f), body, 0o600, -1); err != nil {
			return err
		}
	}
	if err := writeNewFile(filepath.Join(privateDir(id), "env"), envScript(accountEnv(cell.Env, user, home)), 0o400, svcUID); err != nil {
		return err
	}

	rctlPath := filepath.Join(filepath.Dir(a.confPath(id)), id+".rctl")
	if err := os.WriteFile(rctlPath, []byte(rctlScript), 0o700); err != nil {
		return err
	}

	// /srv first, then the volumes on top of it, then the private tmpfs directory, then scratch.
	volumes, err := a.volumeMounts(cell, repo, root)
	if err != nil {
		return err
	}
	scratchHost, err := a.mountScratch(id, lc.Generation, scratchMB(cell.PlacedResources))
	if err != nil {
		return err
	}
	scratch, err := scratchLines(root, scratchHost)
	if err != nil {
		a.releaseScratch(scratchHost)
		return err
	}
	fstab := fmt.Sprintf("%s\t%s/srv\tnullfs\tro\t0\t0\n%s%s\t%s/var/run\tnullfs\trw\t0\t0\n%s",
		repo, root, volumes, privateDir(id), root, scratch)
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
	# mac_angelcloud exposes customer volumes below /srv, plus /tmp and /var/tmp.
	enforce_statfs = 1;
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
	if err := platformLink(snap.Runner.JailSubnet, lc.Index, name, cell.Port, up, down, a.cfg.IPv6, cell.AdditionalPorts...); err != nil {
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
	return nil
}

// writeNewFile replaces path with a new file, never writing through what was there. uid -1
// leaves the owner as root.
func writeNewFile(path, body string, mode os.FileMode, uid int) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if uid >= 0 {
		if err := f.Chown(uid, uid); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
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
// different interface and aren't capped. With ipv6, the link also gets the jail's /127
// (see ipv6.go), and the anchor lets its IPv6 traffic out through the same pipes.
func platformLink(subnet string, index int, jail string, port, upMbit, downMbit int, ipv6 bool, additionalPorts ...int) error {
	ep := epair(index)
	hostIP, jailIP := addresses(subnet, index)
	host6 := ""
	if ipv6 {
		var err error
		if host6, _, err = addresses6(subnet, index); err != nil {
			return err
		}
	}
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
	if ipv6 {
		if _, err := run("ifconfig", ep+"a", "inet6", host6+"/127", "-ifdisabled", "no_dad"); err != nil {
			return err
		}
	}
	upPipe, downPipe := 0, 0
	if upMbit > 0 || downMbit > 0 {
		if err := configurePipes(index, upMbit, downMbit); err != nil {
			return err
		}
		upPipe, downPipe = pipesFor(index)
	}
	if _, err := runInput(anchorRules(ep, hostIP, jailIP, port, upPipe, downPipe, ipv6, additionalPorts...), "pfctl", "-a", "angel/"+jail, "-f", "-"); err != nil {
		if upPipe > 0 {
			deletePipes(index)
		}
		return err
	}
	return nil
}

// stopCell removes a cell's current jail but keeps its address. Called with a.mu held, for a
// jail that died: removing a live one is done off the lock (see beginStop).
func (a *Agent) stopCell(id string) error {
	lc := a.state.Cells[id]
	if lc == nil || lc.Generation == 0 {
		return nil
	}
	if err := a.removeJail(id, lc.Generation, lc.Index); err != nil {
		return err
	}
	a.jailRemoved(id, lc.Generation)
	return nil
}

// removeJail removes a jail and its network plumbing. It only runs commands and touches no
// agent state, so it runs without a.mu: a process that ignores SIGTERM keeps it waiting for
// stop.sh (25 s) and then stop.timeout (30 s).
func (a *Agent) removeJail(id string, gen, index int) error {
	name := jailName(id, gen)
	if jailRunning(name) {
		if _, err := run("jail", "-f", a.confPath(id), "-r", name); err != nil {
			return err
		}
	}
	_, _ = run("rctl", "-r", "jail:"+name)
	_, _ = run("pfctl", "-a", "angel/"+name, "-F", "rules")
	deletePipes(index)
	_, _ = run("ifconfig", epair(index)+"a", "destroy")
	_, _ = run("ifconfig", netEpair(index)+"a", "destroy") // its network interface, if any
	return nil
}

// jailRemoved queues a removed jail's dataset and scratch for cleanup. Its dataset is
// destroyed now if possible, otherwise later: a removed VNET jail lingers as "dying" while
// its TCP connections time out (about a minute), keeping the dataset busy. Needs a.mu.
func (a *Agent) jailRemoved(id string, gen int) {
	if ds := a.jailDataset(id, gen); zfsExists(ds) {
		a.state.Garbage = append(a.state.Garbage, ds)
	}
	a.releaseScratch(scratchDir(id, gen))
	a.collectGarbage()
}

// collectGarbage destroys the datasets of old jails that have finished dying,
// and retries scratch tmpfs mounts a dying jail was still holding.
func (a *Agent) collectGarbage() {
	a.collectScratch()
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

// scratchMB is the scratch cap from a cell's placed resources, in MB.
// Missing means an older cell, which gets no scratch mount.
func scratchMB(raw json.RawMessage) int {
	var placed struct {
		TmpfsMB int `json:"tmpfs_mb"`
	}
	if err := json.Unmarshal(raw, &placed); err != nil || placed.TmpfsMB < 1 {
		return 0
	}
	return placed.TmpfsMB
}

// mountScratch mounts this generation's scratch tmpfs and returns its host path.
// A size of 0 mounts nothing. Pages are not charged to the jail's memoryuse cap.
// size= is the cap, and nosuid is set again on the nullfs lines.
func (a *Agent) mountScratch(id string, gen, sizeMB int) (string, error) {
	if sizeMB < 1 {
		return "", nil
	}
	if err := os.MkdirAll(scratchRoot, 0o700); err != nil {
		return "", err
	}
	dir := scratchDir(id, gen)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	if _, err := run("mount", "-t", "tmpfs", "-o", fmt.Sprintf("size=%dm,mode=1777,nosuid", sizeMB), "tmpfs", dir); err != nil {
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}

// scratchLines are the nullfs mounts of one scratch tmpfs over /tmp and /var/tmp.
// fstab follows symlinks on the host, so a link or a file at either path is refused.
// A template without /var/tmp gets /tmp only.
func scratchLines(root, src string) (string, error) {
	if src == "" {
		return "", nil
	}
	var b strings.Builder
	for _, rel := range []string{"tmp", "var/tmp"} {
		ok, err := scratchTarget(root, rel)
		if err != nil {
			return "", err
		}
		if !ok {
			if rel == "tmp" {
				return "", fmt.Errorf("runtime template has no /tmp directory")
			}
			continue
		}
		fmt.Fprintf(&b, "%s\t%s/%s\tnullfs\trw,nosuid\t0\t0\n", src, root, rel)
	}
	return b.String(), nil
}

func scratchTarget(root, rel string) (bool, error) {
	fi, err := os.Lstat(filepath.Join(root, rel))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false, fmt.Errorf("scratch can't be mounted at /%s: the runtime template has a symlink or a file there", rel)
	}
	return true, nil
}

// releaseScratch unmounts a scratch tmpfs. A mount a dying jail still holds is retried later.
func (a *Agent) releaseScratch(dir string) {
	if dir == "" {
		return
	}
	if err := unmountScratch(dir); err != nil {
		for _, have := range a.state.Scratch {
			if have == dir {
				return
			}
		}
		a.state.Scratch = append(a.state.Scratch, dir)
	}
}

func (a *Agent) collectScratch() {
	var left []string
	for _, dir := range a.state.Scratch {
		if err := unmountScratch(dir); err != nil {
			left = append(left, dir)
		}
	}
	a.state.Scratch = left
}

func unmountScratch(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := run("umount", dir); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "not a file system") || strings.Contains(msg, "not currently mounted") {
			_ = os.Remove(dir)
			return nil
		}
		return err
	}
	return os.Remove(dir)
}

// forgetCell removes what is left of a cell whose jail is gone: its files, its log socket and
// its entry, which frees its address. Needs a.mu.
func (a *Agent) forgetCell(id string) {
	if a.logs != nil {
		a.logs.removeSocket(id)
	}
	_ = os.RemoveAll(privateDir(id))
	_ = os.Remove(a.confPath(id))
	_ = os.Remove(a.fstabPath(id))
	_ = os.Remove(filepath.Join(filepath.Dir(a.confPath(id)), id+".rctl"))
	delete(a.state.Cells, id)
	delete(a.reported, id)
	a.log.Info("cell removed", "cell", id)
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

// Poll outside the reconcile lock. Verify the generation before reporting a result,
// since a stop or restart may have reused the address while the dial was outstanding.
func (a *Agent) watchCellPort(ctx context.Context, id, ip string, port int, local *localCell, generation int) {
	defer func() { a.mu.Lock(); local.probing = false; a.mu.Unlock() }()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(resyncEvery)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			return
		case <-tick.C:
		}
		if !healthy(ip, port) {
			continue
		}
		a.mu.Lock()
		if ctx.Err() == nil && a.state.Cells[id] == local && local.Generation == generation && !local.Stopping && a.reported[id].ActualState == "starting" {
			a.reportCell(ctx, id, api.CellStatus{ActualState: "running", Ready: true, IP: ip})
		}
		a.mu.Unlock()
		return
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
