package agent

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const resourcePolicyVersion = "5"
const resourceViewPolicyVersion = "5-resource-view"

// requireResourceHiding is the boundary for tenant code. The MAC policy cannot
// be unloaded once active, but checking at process startup and again
// immediately before jail creation also catches incomplete host setup.
//
// It reports whether jails get the resource view. With allowView, the runner
// follows the kernel it booted. KKERNEL carries the resource-view policy and
// turns the view on. The stock kernel carries no policy at all, and jails then
// run with neither the view nor hiding, so a host booted on its fallback kernel
// keeps serving. Without allowView the stock v5 policy is required.
func requireResourceHiding(allowView bool) (bool, error) {
	if _, err := run("kldstat", "-q", "-m", "mac_angelcloud"); err != nil {
		if allowView {
			return false, nil
		}
		return false, fmt.Errorf("resource-hiding MAC policy is not loaded (run the runner Ansible playbook and reboot if requested): %w", err)
	}
	got, err := run("sysctl", "-n", "security.mac.angelcloud.version")
	if err != nil {
		return false, fmt.Errorf("reading resource-hiding policy version: %w", err)
	}
	switch got = strings.TrimSpace(got); {
	case got == resourcePolicyVersion:
		return false, nil
	case got == resourceViewPolicyVersion && allowView:
		racct, err := run("sysctl", "-n", "kern.racct.enable")
		if err != nil {
			return false, fmt.Errorf("reading kern.racct.enable: %w", err)
		}
		if strings.TrimSpace(racct) != "1" {
			return false, fmt.Errorf("the jail resource view requires kern.racct.enable=1 at boot")
		}
		return true, nil
	case got == resourceViewPolicyVersion:
		return false, fmt.Errorf("resource-hiding MAC policy version is %q; set resource_view to use it", got)
	default:
		return false, fmt.Errorf("resource-hiding MAC policy version is %q, runner requires %q or %q; install the matching kernel and module and reboot",
			got, resourcePolicyVersion, resourceViewPolicyVersion)
	}
}

// jailResourceScript runs on the host before exec.start for both jail types. With the
// resource view it reserves the jail's CPUs in p; the caller settles the reservation once
// the jail has started or failed to.
func jailResourceScript(name string, raw json.RawMessage, resourceView bool, p *cpuPlacer) (string, error) {
	var script strings.Builder
	if resourceView {
		var placed struct {
			CPU      float64 `json:"cpu"`
			MemoryMB int64   `json:"memory_mb"`
		}
		if err := json.Unmarshal(raw, &placed); err != nil {
			return "", fmt.Errorf("reading jail resource placement: %w", err)
		}
		const maxMemoryMiB = math.MaxUint32 * 4096 / (1 << 20) // 32-bit VM page counters
		if placed.CPU < 0.01 || placed.MemoryMB <= 0 || placed.MemoryMB > maxMemoryMiB {
			return "", fmt.Errorf("invalid jail resource placement (cpu=%g, memory_mb=%d)", placed.CPU, placed.MemoryMB)
		}
		cpus, err := p.place(name, placed.CPU)
		if err != nil {
			return "", err
		}
		list := make([]string, len(cpus))
		for i, c := range cpus {
			list[i] = strconv.Itoa(c)
		}
		// The kernel fixes the jail's CPUs when its first process attaches.
		fmt.Fprintf(&script, "set -e\n/usr/bin/cpuset -l %s -j %s\n", strings.Join(list, ","), shellQuote(name))
	}
	for _, rule := range rctlRules(raw) {
		fmt.Fprintf(&script, "rctl -a jail:%s:%s\n", name, rule)
	}
	return script.String(), nil
}

// cpuPlacer spreads resource-view jails over the host cpuset. Each jail's placed CPUs
// count evenly against the host CPUs it holds, and a new jail takes the least-loaded
// ones. Reservations live in memory: a running jail the placer doesn't know (after a
// runner restart) is read back from the kernel, and a reservation is dropped once its
// jail has been seen running and is gone.
type cpuPlacer struct {
	mu    sync.Mutex
	jails map[string]*cpuReservation
}

type cpuReservation struct {
	cpus  []int
	share float64 // placed CPUs per held host CPU
	seen  bool    // the jail has been seen running
}

func (p *cpuPlacer) place(name string, cpu float64) ([]int, error) {
	out, err := run("cpuset", "-g", "-s", "1")
	if err != nil {
		return nil, fmt.Errorf("reading the default host cpuset: %w", err)
	}
	host, err := parseCPUMask(out)
	if err != nil {
		return nil, fmt.Errorf("host cpuset: %w", err)
	}
	out, err = run("jls", "name")
	if err != nil {
		return nil, fmt.Errorf("listing jails: %w", err)
	}
	live := map[string]bool{}
	for _, n := range strings.Fields(out) {
		live[n] = true
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jails == nil {
		p.jails = map[string]*cpuReservation{}
	}
	for n, r := range p.jails {
		if live[n] {
			r.seen = true
		} else if r.seen {
			delete(p.jails, n)
		}
	}
	for n := range live {
		if _, ok := p.jails[n]; !ok && n != name {
			if r, err := runningReservation(n); err == nil {
				p.jails[n] = r
			}
		}
	}
	load := map[int]float64{}
	for n, r := range p.jails {
		if n != name {
			for _, c := range r.cpus {
				load[c] += r.share
			}
		}
	}
	cpus, err := leastLoadedCPUs(host, load, cpu)
	if err != nil {
		return nil, err
	}
	p.jails[name] = &cpuReservation{cpus: cpus, share: cpu / float64(len(cpus))}
	return cpus, nil
}

// settle keeps a reservation whose jail is running, to be dropped once the jail is gone,
// and drops it otherwise.
func (p *cpuPlacer) settle(name string) {
	running := jailRunning(name)
	p.mu.Lock()
	defer p.mu.Unlock()
	if r, ok := p.jails[name]; ok && running {
		r.seen = true
	} else {
		delete(p.jails, name)
	}
}

// runningReservation reads a running jail's CPUs and pcpu budget from the kernel. A jail
// without a pcpu rule counts as one full CPU on each CPU it may use.
func runningReservation(name string) (*cpuReservation, error) {
	out, err := run("cpuset", "-g", "-j", name)
	if err != nil {
		return nil, err
	}
	cpus, err := parseCPUMask(out)
	if err != nil {
		return nil, err
	}
	r := &cpuReservation{cpus: cpus, share: 1, seen: true}
	rules, _ := run("rctl", "jail:"+name)
	for _, line := range strings.Split(rules, "\n") {
		if _, pct, ok := strings.Cut(strings.TrimSpace(line), ":pcpu:deny="); ok {
			if v, err := strconv.ParseFloat(pct, 64); err == nil && v > 0 {
				r.share = v / 100 / float64(len(cpus))
			}
		}
	}
	return r, nil
}

// parseCPUMask reads the CPU IDs from the first line of cpuset -g output, such as
// "cpuset 1 mask: 0, 1" or "jail 5 mask: 3".
func parseCPUMask(output string) ([]int, error) {
	line, _, _ := strings.Cut(output, "\n")
	_, mask, ok := strings.Cut(line, " mask: ")
	if !ok {
		return nil, fmt.Errorf("unexpected cpuset output %q", line)
	}
	seen := map[int]bool{}
	var cpus []int
	for _, entry := range strings.Split(mask, ",") {
		id, err := strconv.Atoi(strings.TrimSpace(entry))
		if err != nil || id < 0 || seen[id] {
			return nil, fmt.Errorf("invalid CPU list %q", mask)
		}
		seen[id] = true
		cpus = append(cpus, id)
	}
	return cpus, nil
}

// leastLoadedCPUs picks ceil(cpu) host CPUs with the least placed load, lowest ID first
// on ties, and returns them in ascending order. On a host with more than one CPU, CPU 0
// comes last whatever its load: it takes most device interrupts, so a jail gets it only
// when it needs every CPU.
func leastLoadedCPUs(host []int, load map[int]float64, cpu float64) ([]int, error) {
	if cpu > float64(len(host)) {
		return nil, fmt.Errorf("jail placement needs %g CPUs, host cpuset has %d", cpu, len(host))
	}
	spareCPU0 := len(host) > 1
	order := slices.Clone(host)
	slices.SortFunc(order, func(a, b int) int {
		if spareCPU0 && (a == 0) != (b == 0) {
			if a == 0 {
				return 1
			}
			return -1
		}
		if load[a] != load[b] {
			return cmp.Compare(load[a], load[b])
		}
		return cmp.Compare(a, b)
	})
	picked := order[:int(math.Ceil(cpu))]
	slices.Sort(picked)
	return picked, nil
}
