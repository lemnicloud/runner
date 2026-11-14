package agent

import (
	"strings"
	"testing"

	runnerv1 "angelcloud/backend/api/runner/v1"
)

func TestAdditionalPortsThroughProtocolAndFirewall(t *testing.T) {
	cell, err := cellFromProto(&runnerv1.Cell{Id: "cell", DesiredState: runnerv1.CellState_CELL_STATE_RUNNING, Port: 3000, AdditionalPorts: []int32{9090, 8080}})
	if err != nil {
		t.Fatal(err)
	}
	rules := anchorRules("aj11", "100.96.1.22", "100.96.1.23", cell.Port, 23, 24, false, cell.AdditionalPorts...)
	for _, port := range []string{"3000", "9090", "8080"} {
		if !strings.Contains(rules, "from 100.96.1.22 to 100.96.1.23 port "+port+" dnpipe (24, 23)") {
			t.Fatalf("port %s missing or uncapped: %s", port, rules)
		}
	}
	if strings.Count(rules, "pass out") != 3 {
		t.Fatal("unexpected open ports")
	}
}
