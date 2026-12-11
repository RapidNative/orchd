package manager

import (
	"context"
	"log"
	"time"
)

// A workload's first boot runs in the background (provision) and can take
// minutes: docker run, then waiting for the app to answer. Deleting the
// workload while that boot is in flight used to leave it running: the delete
// removed a container that did not exist yet, dropped the records and the data
// dir, and then the boot finished, started its container and re-created the
// data dir. Nothing tracked that container, so it was never suspended or
// removed. The 2026-12-10 load test left 52 such containers and 11 data dirs
// on the staging box, some started 8 minutes after their project was deleted.
//
// Each boot now runs on a context the delete can cancel. The handle is
// registered before the goroutine starts, so a delete that lands first still
// finds it; the delete cancels the boot, waits for it to wind down (it removes
// any container docker managed to create), and only then tears the workload
// down.

// provisionCancelWait bounds how long a delete waits for a cancelled boot to
// return. Cancellation kills the docker CLI and the readiness wait at once, so
// this is only reached when the daemon itself hangs; the delete then goes ahead
// and the boot's own cleanup still removes its container when it returns.
var provisionCancelWait = 30 * time.Second

type provisionRun struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

// startProvision registers a cancellable boot for a just-registered workload
// and runs it in the background.
func (m *Manager) startProvision(workloadID string) {
	ctx, cancel := context.WithCancel(context.Background())
	run := &provisionRun{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	m.mu.Lock()
	if prev := m.provisions[workloadID]; prev != nil {
		prev.cancel() // superseded; never expected, but never leak one
	}
	m.provisions[workloadID] = run
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			if m.provisions[workloadID] == run {
				delete(m.provisions, workloadID)
			}
			m.mu.Unlock()
			cancel()
			close(run.done)
		}()
		m.provision(ctx, workloadID)
	}()
}

// cancelProvisions stops the in-flight boots of the given workloads, if any,
// and waits for them to return: all are cancelled first, then waited on under
// one deadline, so deleting a project with several booting workloads costs one
// wait, not one per workload. Called by the delete paths before teardown.
func (m *Manager) cancelProvisions(workloadIDs ...string) {
	var runs []*provisionRun
	m.mu.Lock()
	for _, id := range workloadIDs {
		if run := m.provisions[id]; run != nil {
			runs = append(runs, run)
		}
	}
	m.mu.Unlock()
	for _, run := range runs {
		run.cancel()
	}
	deadline := time.After(provisionCancelWait)
	for _, run := range runs {
		select {
		case <-run.done:
		case <-deadline:
			log.Printf("delete: %d boot(s) did not stop within %s; deleting anyway", len(runs), provisionCancelWait)
			return
		}
	}
}
