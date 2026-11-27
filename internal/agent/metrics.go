package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	"angelcloud/backend/api"
)

// Metrics: a Prometheus exporter for the cells and volumes on this runner. Jail usage is
// the kernel's rctl accounting, network bytes are interface counters and disk IO is ZFS's
// per-dataset kstats, all read with system calls (metrics_freebsd.go). Volume space comes
// from zfs(8).

// metricsTargets is what a scrape reports on, saved at the end of every reconcile so a
// scrape never waits for one (a reconcile can sit in a git fetch for minutes).
type metricsTargets struct {
	cells   []metricsCell
	volumes []metricsVolume
	repos   []metricsRepo // one per namespace whose repository datasets live here
}

type metricsRepo struct {
	dataset string
	labels  string
}

type metricsCell struct {
	jail     string
	index    int  // its epairs: aj<n> and, in a network, ajn<n>
	private  bool // in a network
	labels   string
	datasets []metricsDataset // its jail root and volumes
}

// metricsDataset is a dataset whose IO is reported, by the object set ID that names its
// kstats. labels are added to the owner's.
type metricsDataset struct {
	objset uint64
	labels string
}

type metricsVolume struct {
	dataset string
	labels  string
}

// ifaceBytes are an interface's byte counters as the host sees them.
type ifaceBytes struct{ in, out uint64 }

func (a *Agent) saveMetricsTargets(snap *api.WatchResponse) {
	t := &metricsTargets{}
	ids := map[string]uint64{} // the object set IDs still in use, which replace the cache
	dataset := func(ds, labels string) []metricsDataset {
		if id, ok := a.objsetID(ds); ok {
			ids[ds] = id
			return []metricsDataset{{objset: id, labels: labels}}
		}
		return nil
	}
	for _, c := range snap.Cells {
		lc := a.state.Cells[c.ID]
		if c.DesiredState != "running" || lc == nil || lc.Generation == 0 || lc.Stopping {
			continue
		}
		mc := metricsCell{
			jail:     jailName(c.ID, lc.Generation),
			index:    lc.Index,
			private:  c.Network != nil,
			labels:   labelSet("namespace_id", c.NamespaceID, "service_id", c.ServiceID, "service", c.ServiceName, "cell_id", c.ID, "slot", strconv.Itoa(c.Slot)),
			datasets: dataset(a.jailDataset(c.ID, lc.Generation), labelSet("dataset", "root")),
		}
		for _, v := range c.Volumes {
			mc.datasets = append(mc.datasets, dataset(a.volumeDataset(v.NamespaceID, v.ID), labelSet("dataset", "volume", "volume_id", v.ID))...)
		}
		t.cells = append(t.cells, mc)
	}
	for _, q := range snap.Quotas {
		t.repos = append(t.repos, metricsRepo{
			dataset: a.cfg.ZFSPrefix + "/repos/" + q.NamespaceID,
			labels:  labelSet("namespace_id", q.NamespaceID),
		})
	}
	a.objsetIDs = ids
	live := map[string]bool{}
	for _, v := range snap.Volumes {
		if v.DesiredState != "deleted" {
			live[v.ID] = true
		}
	}
	a.exportCounters.Range(func(key, value any) bool {
		if !live[value.(*exportCounters).volume] {
			a.exportCounters.Delete(key)
		}
		return true
	})
	for _, v := range snap.Volumes {
		if v.DesiredState == "deleted" {
			continue
		}
		service := v.ServiceID
		if service == "" {
			service = "(none)"
		}
		t.volumes = append(t.volumes, metricsVolume{
			dataset: a.volumeDataset(v.NamespaceID, v.ID),
			labels:  labelSet("namespace_id", v.NamespaceID, "service_id", service, "volume_id", v.ID, "storage_type", volumeStorageType(v)),
		})
	}
	a.metricsTargets.Store(t)
}

// volumeStorageType is how a volume is reached: disk (only its service and the console),
// s3_private (with an access key) or s3_public (anyone can read it). Public needs S3.
func volumeStorageType(v api.Volume) string {
	switch {
	case !v.S3:
		return "disk"
	case v.Public:
		return "s3_public"
	default:
		return "s3_private"
	}
}

// objsetID is a dataset's object set ID, which names its kstats. It never changes for a
// dataset, so it's looked up once and cached. A dataset not there yet is retried next pass.
func (a *Agent) objsetID(ds string) (uint64, bool) {
	if id, ok := a.objsetIDs[ds]; ok {
		return id, true
	}
	out, err := run("zfs", "get", "-Hp", "-o", "value", "objsetid", ds)
	if err != nil {
		return 0, false
	}
	id, err := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	return id, err == nil
}

// serveMetrics serves /metrics on metrics_listen until ctx ends. Empty turns it off.
func (a *Agent) serveMetrics(ctx context.Context) error {
	if a.cfg.MetricsListen == "" {
		return nil
	}
	ln, err := net.Listen("tcp", a.cfg.MetricsListen)
	if err != nil {
		return fmt.Errorf("metrics listener: %w", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", a.handleMetrics)
	srv := &http.Server{Handler: mux}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && ctx.Err() == nil {
			a.log.Error("metrics server stopped", "error", err)
		}
	}()
	a.log.Info("serving metrics", "address", a.cfg.MetricsListen)
	return nil
}

func (a *Agent) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	t := a.metricsTargets.Load()
	if t == nil {
		t = &metricsTargets{}
	}
	cpu := &family{"angelcloud_cell_cpu_percent", "gauge", "CPU use in percent of one core (rctl pcpu).", nil}
	mem := &family{"angelcloud_cell_memory_bytes", "gauge", "Resident memory (rctl memoryuse).", nil}
	read := &family{"angelcloud_cell_disk_read_bytes_total", "counter", "Bytes read from the cell's jail root and volumes, by dataset (zfs kstat nread).", nil}
	write := &family{"angelcloud_cell_disk_write_bytes_total", "counter", "Bytes written to the cell's jail root and volumes, by dataset (zfs kstat nwritten).", nil}
	repoUsed := &family{"angelcloud_repo_used_bytes", "gauge", "Space the namespace's repository datasets use (zfs used of repos/<namespace>).", nil}
	repoQuota := &family{"angelcloud_repo_quota_bytes", "gauge", "The namespace's repository cap (zfs quota of repos/<namespace>). Absent when there is no cap.", nil}
	rx := &family{"angelcloud_cell_network_receive_bytes_total", "counter", "Bytes the cell received, by interface (platform or private).", nil}
	tx := &family{"angelcloud_cell_network_transmit_bytes_total", "counter", "Bytes the cell sent, by interface (platform or private).", nil}
	used := &family{"angelcloud_volume_used_bytes", "gauge", "Space the volume uses (zfs used), by how it is reached.", nil}
	snapshotUsed := &family{"angelcloud_volume_snapshot_used_bytes", "gauge", "Additional allocated space retained by all volume snapshots (zfs usedbysnapshots).", nil}
	liveUsed := &family{"angelcloud_volume_live_used_bytes", "gauge", "Space attributed to the live volume dataset (zfs usedbydataset).", nil}
	quota := &family{"angelcloud_volume_quota_bytes", "gauge", "The volume's size (zfs refquota), by how it is reached.", nil}
	logQueueEntries := &family{"angelcloud_log_queue_entries", "gauge", "Service log entries waiting for delivery to VictoriaLogs.", nil}
	logQueueBytes := &family{"angelcloud_log_queue_bytes", "gauge", "Bytes of service logs waiting for delivery to VictoriaLogs.", nil}
	logDropped := &family{"angelcloud_log_entries_dropped_total", "counter", "Service log entries discarded by the runner.", nil}
	logTruncated := &family{"angelcloud_log_entries_truncated_total", "counter", "Service log entries truncated to the maximum message size.", nil}
	logDeliveryErrors := &family{"angelcloud_log_delivery_errors_total", "counter", "Failed VictoriaLogs delivery attempts.", nil}
	if a.logs != nil {
		logQueueEntries.add("", a.logs.queueEntries.Load())
		logQueueBytes.add("", a.logs.queueSize.Load())
		logDropped.add(labelSet("reason", "queue_full"), int64(a.logs.dropped.Load()))
		logDropped.add(labelSet("reason", "disabled"), int64(a.logs.disabledDrops.Load()))
		logDropped.add(labelSet("reason", "rejected"), int64(a.logs.rejectedDrops.Load()))
		logTruncated.add("", int64(a.logs.truncated.Load()))
		logDeliveryErrors.add("", int64(a.logs.deliveryErrs.Load()))
	}

	counters, err := interfaceBytes()
	if err != nil {
		a.log.Warn("metrics: reading interface counters", "error", err)
	}
	pool, _, _ := strings.Cut(a.cfg.ZFSPrefix, "/")
	var usageErr, ioErr error
	// datasetIO is a dataset's bytes read and written. A dataset destroyed since the last
	// reconcile (a restarted jail's old root) is skipped quietly.
	datasetIO := func(d metricsDataset) (nread, nwritten uint64, ok bool) {
		base := fmt.Sprintf("kstat.zfs.%s.dataset.objset-0x%x.", pool, d.objset)
		nread, err := sysctlUint64(base + "nread")
		if err == nil {
			nwritten, err = sysctlUint64(base + "nwritten")
		}
		if err != nil && !errors.Is(err, syscall.ENOENT) {
			ioErr = err
		}
		return nread, nwritten, err == nil
	}
	for _, c := range t.cells {
		if u, err := jailUsage(c.jail); err != nil {
			usageErr = err
		} else {
			cpu.add(c.labels, u["pcpu"])
			mem.add(c.labels, u["memoryuse"])
		}
		for _, d := range c.datasets {
			if nread, nwritten, ok := datasetIO(d); ok {
				read.add(c.labels+","+d.labels, int64(nread))
				write.add(c.labels+","+d.labels, int64(nwritten))
			}
		}
		ifaces := [][2]string{{"platform", epair(c.index) + "a"}}
		if c.private {
			ifaces = append(ifaces, [2]string{"private", netEpair(c.index) + "a"})
		}
		for _, i := range ifaces {
			n, ok := counters[i[1]]
			if !ok {
				continue
			}
			// These are the host side of the cell's epair: what the cell sends arrives here as input.
			labels := c.labels + "," + labelSet("iface", i[0])
			rx.add(labels, int64(n.out))
			tx.add(labels, int64(n.in))
		}
	}
	if usageErr != nil {
		a.log.Warn("metrics: reading jail usage", "error", usageErr)
	}
	if ioErr != nil {
		a.log.Warn("metrics: reading dataset IO", "error", ioErr)
	}

	if len(t.volumes) > 0 {
		space, err := zfsSpace(a.cfg.ZFSPrefix+"/volumes", 2, "used,refquota,usedbysnapshots,usedbydataset")
		if err != nil {
			a.log.Warn("metrics: reading volume space", "error", err)
		}
		for _, v := range t.volumes {
			if s, ok := space[v.dataset]; ok {
				used.add(v.labels, s["used"])
				if n, ok := s["usedbysnapshots"]; ok {
					snapshotUsed.add(v.labels, n)
				}
				if n, ok := s["usedbydataset"]; ok {
					liveUsed.add(v.labels, n)
				}
				quota.add(v.labels, s["refquota"])
			}
		}
	}
	if len(t.repos) > 0 {
		space, err := zfsSpace(a.cfg.ZFSPrefix+"/repos", 1, "used,quota")
		if err != nil {
			a.log.Warn("metrics: reading repository space", "error", err)
		}
		for _, r := range t.repos {
			s, ok := space[r.dataset]
			if !ok {
				continue
			}
			repoUsed.add(r.labels, s["used"])
			// ZFS reports quota=none as 0, the same as a cap of none, so 0 is left out.
			if q := s["quota"]; q > 0 {
				repoQuota.add(r.labels, q)
			}
		}
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	if a.storage != nil {
		receive := &family{"angelcloud_s3_receive_bytes_total", "counter", "S3 object payload bytes received from clients by volumes.", nil}
		transmit := &family{"angelcloud_s3_transmit_bytes_total", "counter", "S3 object payload bytes transmitted from volumes to clients.", nil}
		a.storage.counters.Range(func(_, v any) bool {
			c := v.(*storageCounters)
			name := c.name
			if policy := a.storage.latest.Load(); policy != nil {
				for _, bucket := range policy.state.Buckets {
					if bucket.Id == c.volume {
						name = bucket.Name
						break
					}
				}
			}
			labels := labelSet("namespace_id", c.namespace, "volume_id", c.volume, "volume", name)
			receive.add(labels, int64(c.receive.Load()))
			transmit.add(labels, int64(c.transmit.Load()))
			return true
		})
		receive.write(w)
		transmit.write(w)
	}

	exportArchived := &family{"angelcloud_volume_export_archived_bytes_total", "counter", "Uncompressed file bytes volume exports archived, every attempt included.", nil}
	exportTransmit := &family{"angelcloud_volume_export_transmit_bytes_total", "counter", "Compressed archive bytes volume exports sent and their destination acknowledged.", nil}
	a.exportCounters.Range(func(_, v any) bool {
		c := v.(*exportCounters)
		labels := labelSet("namespace_id", c.namespace, "volume_id", c.volume, "destination", c.destination)
		exportArchived.add(labels, int64(c.archived.Load()))
		exportTransmit.add(labels, int64(c.transmit.Load()))
		return true
	})
	exportArchived.write(w)
	exportTransmit.write(w)

	for _, f := range []*family{cpu, mem, read, write, repoUsed, repoQuota, rx, tx, used, snapshotUsed, liveUsed, quota, logQueueEntries, logQueueBytes, logDropped, logTruncated, logDeliveryErrors} {
		f.write(w)
	}
}

// zfsSpace returns the named properties, in bytes, of every filesystem up to depth levels
// under root, keyed by dataset name.
func zfsSpace(root string, depth int, props string) (map[string]map[string]int64, error) {
	out, err := run("zfs", "get", "-Hp", "-r", "-d", strconv.Itoa(depth), "-t", "filesystem", "-o", "name,property,value", props, root)
	if err != nil {
		return nil, err
	}
	space := map[string]map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			continue
		}
		n, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil {
			continue
		}
		if space[f[0]] == nil {
			space[f[0]] = map[string]int64{}
		}
		space[f[0]][f[1]] = n
	}
	return space, nil
}

// family is one metric in the Prometheus text format: its samples must be written together.
type family struct {
	name, typ, help string
	samples         []string
}

func (f *family) add(labels string, v int64) {
	if labels == "" {
		f.samples = append(f.samples, fmt.Sprintf("%s %d\n", f.name, v))
		return
	}
	f.samples = append(f.samples, fmt.Sprintf("%s{%s} %d\n", f.name, labels, v))
}

func (f *family) write(w io.Writer) {
	if len(f.samples) == 0 {
		return
	}
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", f.name, f.help, f.name, f.typ)
	for _, s := range f.samples {
		io.WriteString(w, s)
	}
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// labelSet renders name/value pairs as Prometheus labels: a="1",b="2".
func labelSet(pairs ...string) string {
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, pairs[i]+`="`+labelEscaper.Replace(pairs[i+1])+`"`)
	}
	return strings.Join(parts, ",")
}
