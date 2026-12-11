package manager

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/store"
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

// A gateway wake (EnsureRunning) races a delete the same way, over a shorter
// window: it can be inside rt.Start when the delete stops the container, and
// then start one the delete never sees. Deletes mark their workloads first;
// a wake or boot that finishes while a delete runs, or after it removed the
// workload, discards its container instead of going live.

func (m *Manager) markDeleting(ids ...string) {
	m.mu.Lock()
	for _, id := range ids {
		m.deleting[id]++
	}
	m.mu.Unlock()
}

func (m *Manager) unmarkDeleting(ids ...string) {
	m.mu.Lock()
	for _, id := range ids {
		if m.deleting[id]--; m.deleting[id] <= 0 {
			delete(m.deleting, id)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) isDeleting(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deleting[id] > 0
}

// markLiveUnlessDeleted marks a freshly started instance live, unless its
// workload is being deleted or already gone. The deleting check and the live
// entry share m.mu, so a delete that marks after this either sees the entry
// (and forgets it, after stopping the container) or this sees the mark.
func (m *Manager) markLiveUnlessDeleted(id, addr string) bool {
	if _, err := m.store.GetWorkload(id); err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleting[id] > 0 {
		return false
	}
	now := time.Now()
	m.live[id] = &liveInstance{addr: addr, lastSeen: now, startedAt: now}
	delete(m.unowned, id)
	return true
}

// goLiveUnlessDeleted is the end of every path that (re)starts a workload's
// container under its refLock (wake, start, reboot, reset, restore, the restart
// after a backup): deletes don't take that lock, so any of them can finish
// after a delete stopped the container it knew about. It marks the instance
// live, or, when the workload is being deleted or gone, removes the container
// and reports false.
func (m *Manager) goLiveUnlessDeleted(w *store.Workload, addr, what string) bool {
	if m.markLiveUnlessDeleted(w.ID, addr) {
		return true
	}
	log.Printf("%s %s: deleted while it booted; removing its container", what, w.ID)
	m.discardBoot(w)
	return false
}

// discardBoot removes the container a boot or wake started for a workload
// that is being deleted. When the delete has already finished, it also
// reclaims the data dir the boot re-created (Create makes it) and the project
// dir if that is now empty; otherwise the delete reclaims them itself.
func (m *Manager) discardBoot(w *store.Workload) {
	_ = m.rt.Stop(context.Background(), w.ID)
	m.forget(w.ID)
	if _, err := m.store.GetWorkload(w.ID); err == nil {
		return
	}
	runtime.RemoveWorkloadMounts(w.DataDir)
	m.reclaimPath(w.DataDir)
	projects := filepath.Join(filepath.Clean(m.cfg.DataRoot), "projects") + string(os.PathSeparator)
	if parent := filepath.Dir(filepath.Clean(w.DataDir)); strings.HasPrefix(parent, projects) {
		_ = os.Remove(parent) // the project dir, only when now empty
	}
}

// acquireBootSlot waits for one of cfg.ProvisionConcurrency first-boot slots.
// ok is false when ctx ends first (the workload was deleted while queued).
func (m *Manager) acquireBootSlot(ctx context.Context, workloadID string) (release func(), ok bool) {
	if m.bootSlots == nil {
		return func() {}, true
	}
	select {
	case m.bootSlots <- struct{}{}:
		return func() { <-m.bootSlots }, true
	default:
	}
	log.Printf("provision %s: %d boots in flight, queued for a slot", workloadID, cap(m.bootSlots))
	select {
	case m.bootSlots <- struct{}{}:
		return func() { <-m.bootSlots }, true
	case <-ctx.Done():
		return nil, false
	}
}
