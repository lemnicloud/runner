package agent

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"

	"angelcloud/backend/api"
)

// Metrics: a Prometheus exporter for the cells and volumes on this runner. Jail usage is
// the kernel's rctl accounting and network bytes are interface counters, both read with
// system calls (metrics_freebsd.go). Volume space comes from zfs(8).

// metricsTargets is what a scrape reports on, saved at the end of every reconcile so a
// scrape never waits for one (a reconcile can sit in a git fetch for minutes).
type metricsTargets struct {
	cells   []metricsCell
	volumes []metricsVolume
}

type metricsCell struct {
	jail    string
	index   int  // its epairs: aj<n> and, in a network, ajn<n>
	private bool // in a network
	labels  string
}

type metricsVolume struct {
	dataset string
	labels  string
}

// ifaceBytes are an interface's byte counters as the host sees them.
type ifaceBytes struct{ in, out uint64 }

func (a *Agent) saveMetricsTargets(snap *api.WatchResponse) {
	t := &metricsTargets{}
	for _, c := range snap.Cells {
		lc := a.state.Cells[c.ID]
		if c.DesiredState != "running" || lc == nil || lc.Generation == 0 {
			continue
		}
		t.cells = append(t.cells, metricsCell{
			jail:    jailName(c.ID, lc.Generation),
			index:   lc.Index,
			private: c.Network != nil,
			labels: labelSet("namespace_id", c.NamespaceID, "service_id", c.ServiceID, "service", c.ServiceName,
				"cell_id", c.ID, "slot", strconv.Itoa(c.Slot)),
		})
	}
	for _, v := range snap.Volumes {
		if v.DesiredState == "deleted" {
			continue
		}
		t.volumes = append(t.volumes, metricsVolume{
			dataset: a.volumeDataset(v.NamespaceID, v.ID),
			labels:  labelSet("namespace_id", v.NamespaceID, "volume_id", v.ID),
		})
	}
	a.metricsTargets.Store(t)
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
	read := &family{"angelcloud_cell_disk_read_bytes_per_second", "gauge", "Disk read rate (rctl readbps).", nil}
	write := &family{"angelcloud_cell_disk_write_bytes_per_second", "gauge", "Disk write rate (rctl writebps).", nil}
	rx := &family{"angelcloud_cell_network_receive_bytes_total", "counter", "Bytes the cell received, by interface (platform or private).", nil}
	tx := &family{"angelcloud_cell_network_transmit_bytes_total", "counter", "Bytes the cell sent, by interface (platform or private).", nil}
	used := &family{"angelcloud_volume_used_bytes", "gauge", "Space the volume uses (zfs used).", nil}
	quota := &family{"angelcloud_volume_quota_bytes", "gauge", "The volume's size (zfs refquota).", nil}

	counters, err := interfaceBytes()
	if err != nil {
		a.log.Warn("metrics: reading interface counters", "error", err)
	}
	var usageErr error
	for _, c := range t.cells {
		if u, err := jailUsage(c.jail); err != nil {
			usageErr = err
		} else {
			cpu.add(c.labels, u["pcpu"])
			mem.add(c.labels, u["memoryuse"])
			read.add(c.labels, u["readbps"])
			write.add(c.labels, u["writebps"])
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

	if len(t.volumes) > 0 {
		space, err := zfsSpace(a.cfg.ZFSPrefix + "/volumes")
		if err != nil {
			a.log.Warn("metrics: reading volume space", "error", err)
		}
		for _, v := range t.volumes {
			if s, ok := space[v.dataset]; ok {
				used.add(v.labels, s["used"])
				quota.add(v.labels, s["refquota"])
			}
		}
	}

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	for _, f := range []*family{cpu, mem, read, write, rx, tx, used, quota} {
		f.write(w)
	}
}

// zfsSpace returns used and refquota, in bytes, of every filesystem up to two levels under
// root (volumes/<namespace>/<volume>), keyed by dataset name.
func zfsSpace(root string) (map[string]map[string]int64, error) {
	out, err := run("zfs", "get", "-Hp", "-r", "-d", "2", "-t", "filesystem", "-o", "name,property,value", "used,refquota", root)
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
