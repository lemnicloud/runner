package agent

import (
	"encoding/json"
	"fmt"
	"strconv"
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
// the load balancer's connection to its port is (down, up).
func anchorRules(ep, hostIP, jailIP string, port, upPipe, downPipe int) string {
	in := fmt.Sprintf("pass in quick on %sa inet to any keep state", ep)
	if upPipe > 0 {
		in += fmt.Sprintf(" dnpipe (%d, %d)", upPipe, downPipe)
	}
	rules := in + "\n"
	if port > 0 {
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
// cap still has one rule shape. If dummynet isn't loaded, load it and try once more;
// dummynet_load="YES" in loader.conf is what keeps it across reboots.
func configurePipes(index, upMbit, downMbit int) error {
	err := applyPipes(index, upMbit, downMbit)
	if err == nil {
		return nil
	}
	if _, lerr := run("kldload", "dummynet"); lerr != nil {
		deletePipes(index)
		return fmt.Errorf("network cap: %w (dummynet_load=\"YES\" in /boot/loader.conf)", err)
	}
	if err := applyPipes(index, upMbit, downMbit); err != nil {
		deletePipes(index)
		return fmt.Errorf("network cap: %w", err)
	}
	return nil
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
