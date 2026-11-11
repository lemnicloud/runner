package agent

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"angelcloud/backend/api"
)

// Volume capacity is allocated by the control plane across runners. Each local parent quota
// includes live data and snapshots; individual refquotas continue to cap a volume's live data.
// Deleting volumes keep their allocation until their datasets have actually been destroyed.
func volumeBudgets(volumes []api.Volume) map[string]int64 {
	budgets := map[string]int64{}
	for _, v := range volumes {
		budgets[v.NamespaceID] += int64(v.SizeMB) << 20
	}
	return budgets
}

func (a *Agent) reconcileVolumeQuotas(ctx context.Context, volumes []api.Volume) map[string]error {
	failures := map[string]error{}
	for namespace, bytes := range volumeBudgets(volumes) {
		if bytes <= 0 {
			failures[namespace] = fmt.Errorf("invalid namespace volume budget")
			continue
		}
		if err := a.ensureNamespaceRoot("volumes", namespace); err != nil {
			failures[namespace] = err
			continue
		}
		root := a.cfg.ZFSPrefix + "/volumes/" + namespace
		commandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := runContext(commandCtx, "zfs", "set", "quota="+strconv.FormatInt(bytes, 10), root)
		cancel()
		if err != nil {
			failures[namespace] = err
			a.log.Error("setting namespace volume quota", "namespace", namespace, "error", err)
		}
	}
	return failures
}
