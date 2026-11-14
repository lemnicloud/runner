package agent

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Network caps are dummynet pipes on the cell's platform epair. Private-network
// traffic never reaches them: it crosses the angelnet bridge, which pf doesn't
// filter, and DNS to the cell resolver is a quick pass in the main ruleset.
// Pipe numbers come from the epair index, unique on the runner: 2n+1 up, 2n+2 down.

func netBandwidth(raw json.RawMessage) (up, down int) {
	var v struct {
		Up   int `json:"net_up_mbps"`
		Down int `json:"net_down_mbps"`
	}
	_ = json.Unmarshal(raw, &v)
	if v.Up < 0 {
		v.Up = 0
	}
	if v.Down < 0 {
		v.Down = 0
	}
	return v.Up, v.Down
}

func pipesFor(index int) (up, down int) {
	return 2*index + 1, 2*index + 2
}

// bwArg is a dummynet bandwidth. 0 means unlimited.
func bwArg(mbit int) string {
	if mbit <= 0 {
		return "0"
	}
	return fmt.Sprintf("%dMbit/s", mbit)
}

func pipeConfig(pipe, mbit int) []string {
	return []string{"pipe", strconv.Itoa(pipe), "config", "bw", bwArg(mbit), "queue", "256KB"}
}

// anchorRules is one jail's pf anchor. upPipe and downPipe are 0 when the tier sets
// no network cap. With state, the first pipe takes packets in the rule's direction
// and the second takes the replies, so a cell's own connections are (up, down) and
// the load balancer's connection to its port is (down, up). With ipv6, the cell's IPv6
// connections go through the same pipes, so one cap covers both families. The load
// balancer reaches cells over IPv4 only.
func anchorRules(ep, hostIP, jailIP string, port, upPipe, downPipe int, ipv6 bool, additionalPorts ...int) string {
	families := []string{"inet"}
	if ipv6 {
		families = append(families, "inet6")
	}
	rules := ""
	for _, af := range families {
		in := fmt.Sprintf("pass in quick on %sa %s to any keep state", ep, af)
		if upPipe > 0 {
			in += fmt.Sprintf(" dnpipe (%d, %d)", upPipe, downPipe)
		}
		rules += in + "\n"
	}
	for _, port := range append([]int{port}, additionalPorts...) {
		if port < 1 || port > 65535 {
			continue
		}
		out := fmt.Sprintf("pass out quick on %sa inet proto tcp from %s to %s port %d", ep, hostIP, jailIP, port)
		if upPipe > 0 {
			out += fmt.Sprintf(" dnpipe (%d, %d)", downPipe, upPipe)
		}
		rules += out + "\n"
	}
	return rules
}

func applyPipes(index, upMbit, downMbit int) error {
	up, down := pipesFor(index)
	for _, args := range [][]string{pipeConfig(up, upMbit), pipeConfig(down, downMbit)} {
		if _, err := run("dnctl", args...); err != nil {
			return err
		}
	}
	return nil
}

// configurePipes creates the jail's two pipes before pf loads rules that name them.
// A direction left at 0 is unlimited (dummynet's bw 0), so a tier that sets only one
// cap still has one rule shape.
func configurePipes(index, upMbit, downMbit int) error {
	if err := loadDummynet(); err != nil {
		return err
	}
	if err := applyPipes(index, upMbit, downMbit); err != nil {
		deletePipes(index)
		return fmt.Errorf("network cap: %w", err)
	}
	return nil
}

// loadDummynet loads the module when it isn't loaded yet; dummynet_load="YES" in
// loader.conf is what keeps it across reboots. Two cells starting at once may both try,
// so a failed load counts if the module is there afterwards.
//
// It also turns on io_fast: a packet whose pipe has no backlog goes straight through
// instead of waiting for the next clock tick. Without it, a cell capped in both directions
// falls well short of its caps, because the ACKs for one direction wait a tick each in the
// other direction's pipe. On the dev VM (kern.hz=100), caps of 50 up and 50 down gave 25
// and 18 Mbit/s without it, and 47 and 48 with it.
func loadDummynet() error {
	if !dummynetLoaded() {
		if _, err := run("kldload", "dummynet"); err != nil && !dummynetLoaded() {
			return fmt.Errorf("network cap: loading dummynet: %w (dummynet_load=\"YES\" in /boot/loader.conf)", err)
		}
	}
	if out, err := run("sysctl", "-n", "net.inet.ip.dummynet.io_fast"); err != nil || strings.TrimSpace(out) != "1" {
		if _, err := run("sysctl", "net.inet.ip.dummynet.io_fast=1"); err != nil {
			return fmt.Errorf("network cap: %w", err)
		}
	}
	return nil
}

func dummynetLoaded() bool {
	_, err := run("kldstat", "-q", "-m", "dummynet")
	return err == nil
}

func deletePipeArgs(index int) [][]string {
	up, down := pipesFor(index)
	return [][]string{
		{"pipe", "delete", strconv.Itoa(up)},
		{"pipe", "delete", strconv.Itoa(down)},
	}
}

func deletePipes(index int) {
	for _, args := range deletePipeArgs(index) {
		_, _ = run("dnctl", args...)
	}
}
