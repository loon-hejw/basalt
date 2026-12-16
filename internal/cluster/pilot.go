package cluster

import (
	"log"
	"os"
	"sync/atomic"
)

var pilotEnabled = os.Getenv("BASALT_PILOT_METRICS") == "1"
var activeReconciles atomic.Int64

var totalReconciles atomic.Uint64

func observeReconcile() func() {
	n := activeReconciles.Add(1)
	totalReconciles.Add(1)
	if pilotEnabled {
		log.Printf("pilot_reconcile_active=%d", n)
	}
	return func() { activeReconciles.Add(-1) }
}
