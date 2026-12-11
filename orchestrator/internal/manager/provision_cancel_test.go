package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/store"
)

// slowBoot is a runtime whose Create behaves like docker run + wait-ready on a
// busy box: it makes the data dir and "creates the container" at once, then
// blocks until released. honorCtx=false models a daemon that ignores the
// killed CLI and finishes anyway.
type slowBoot struct {
	runtime.Runtime
	honorCtx bool
	release  chan struct{}
	started  chan string

	mu         sync.Mutex
	containers map[string]bool // ref -> container exists
}

func newSlowBoot(honorCtx bool) *slowBoot {
	return &slowBoot{
		Runtime:    runtime.NewMockDriver(),
		honorCtx:   honorCtx,
		release:    make(chan struct{}),
		started:    make(chan string, 16),
		containers: map[string]bool{},
	}
}

func (s *slowBoot) Create(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	_ = os.MkdirAll(spec.DataDir, 0o700)
	s.mu.Lock()
	s.containers[spec.Ref] = true
	s.mu.Unlock()
	s.started <- spec.Ref
	if s.honorCtx {
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else {
		<-s.release
	}
	return &runtime.Instance{Ref: spec.Ref, State: runtime.StateRunning, Addr: "127.0.0.1:1", StartedAt: time.Now()}, nil
}

func (s *slowBoot) Stop(_ context.Context, ref string) error {
	s.mu.Lock()
	delete(s.containers, ref)
	s.mu.Unlock()
	return nil
}

func (s *slowBoot) running() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for ref := range s.containers {
		out = append(out, ref)
	}
	return out
}

func provisionTestManager(t *testing.T, rt runtime.Runtime) (*Manager, store.Store, string) {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	m := New(config.Config{DataRoot: root}, st, rt)
	return m, st, root
}

// registerBooting records project p with workloads a and b and starts their
// boots, the way CreateProject does.
func registerBooting(t *testing.T, m *Manager, st store.Store, root string, rt *slowBoot) []*store.Workload {
	t.Helper()
	_ = st.PutProject(&store.Project{ID: "p"})
	var ws []*store.Workload
	for _, id := range []string{"a", "b"} {
		w := &store.Workload{ID: id, ProjectID: "p", Type: runtime.WorkloadRapidNativeDev, DataDir: filepath.Join(root, "projects", "p", id)}
		if err := st.PutWorkload(w); err != nil {
			t.Fatal(err)
		}
		ws = append(ws, w)
		m.startProvision(id)
	}
	for range ws {
		select {
		case <-rt.started:
		case <-time.After(5 * time.Second):
			t.Fatal("boot never started")
		}
	}
	return ws
}

func waitNoProvisions(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		n := len(m.provisions)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("provisions still registered")
}

func TestDeleteProject_CancelsBootsInFlight(t *testing.T) {
	rt := newSlowBoot(true)
	m, st, root := provisionTestManager(t, rt)
	registerBooting(t, m, st, root, rt)

	start := time.Now()
	if err := m.DeleteProject(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("delete took %s waiting on the boots", d)
	}
	close(rt.release) // a late release must change nothing
	waitNoProvisions(t, m)

	if c := rt.running(); len(c) != 0 {
		t.Fatalf("containers left after delete: %v", c)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "p")); !os.IsNotExist(err) {
		t.Fatalf("project dir left after delete (err=%v)", err)
	}
	if m.isLive("a") || m.isLive("b") {
		t.Fatal("a deleted workload is marked live")
	}
}

func TestDeleteWorkload_CancelsItsBoot(t *testing.T) {
	rt := newSlowBoot(true)
	m, st, root := provisionTestManager(t, rt)
	registerBooting(t, m, st, root, rt)

	if err := m.DeleteWorkload(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if c := rt.running(); len(c) != 1 || c[0] != "b" {
		t.Fatalf("containers after deleting a = %v, want only b still booting", c)
	}
	close(rt.release)
	waitNoProvisions(t, m)
	if w, err := st.GetWorkload("b"); err != nil || w.State != runtime.StateRunning {
		t.Fatalf("b should finish booting: %+v %v", w, err)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "p", "a")); !os.IsNotExist(err) {
		t.Fatalf("a's data dir left after delete (err=%v)", err)
	}
	if m.isLive("a") {
		t.Fatal("deleted workload a is marked live")
	}
	if c := rt.running(); len(c) != 1 || c[0] != "b" {
		t.Fatalf("containers after the boots settled = %v, want only b", c)
	}
}

// A daemon that ignores the cancelled CLI finishes the boot after the delete
// gave up waiting: the boot itself must remove its container and data dir.
func TestDeleteProject_BootThatFinishesAfterTheDeleteCleansUp(t *testing.T) {
	old := provisionCancelWait
	provisionCancelWait = 50 * time.Millisecond
	t.Cleanup(func() { provisionCancelWait = old })

	rt := newSlowBoot(false)
	m, st, root := provisionTestManager(t, rt)
	registerBooting(t, m, st, root, rt)

	if err := m.DeleteProject(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	close(rt.release) // the boots finish now, after the delete
	waitNoProvisions(t, m)

	if c := rt.running(); len(c) != 0 {
		t.Fatalf("containers left after a late boot: %v", c)
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "p")); !os.IsNotExist(err) {
		t.Fatalf("project dir re-created by a late boot (err=%v)", err)
	}
	if m.isLive("a") || m.isLive("b") {
		t.Fatal("a deleted workload is marked live")
	}
}

func TestProvision_UncancelledBootStillRuns(t *testing.T) {
	rt := newSlowBoot(true)
	m, st, root := provisionTestManager(t, rt)
	registerBooting(t, m, st, root, rt)
	close(rt.release)
	waitNoProvisions(t, m)
	for _, id := range []string{"a", "b"} {
		w, err := st.GetWorkload(id)
		if err != nil || w.State != runtime.StateRunning {
			t.Fatalf("%s: %+v %v", id, w, err)
		}
		if !m.isLive(id) {
			t.Fatalf("%s not live", id)
		}
	}
}

func (s *slowBoot) Start(ctx context.Context, spec runtime.Spec) (*runtime.Instance, error) {
	return s.Create(ctx, spec)
}

func wakeInBackground(m *Manager, id string) chan error {
	done := make(chan error, 1)
	go func() {
		_, err := m.EnsureRunning(context.Background(), id)
		done <- err
	}()
	return done
}

func putSleepingWorkload(t *testing.T, st store.Store, root, id string) {
	t.Helper()
	_ = st.PutProject(&store.Project{ID: "p"})
	w := &store.Workload{ID: id, ProjectID: "p", Type: runtime.WorkloadRapidNativeDev, State: runtime.StateSuspended, DataDir: filepath.Join(root, "projects", "p", id)}
	if err := st.PutWorkload(w); err != nil {
		t.Fatal(err)
	}
}

// A wake inside rt.Start when the project is deleted used to finish after the
// delete and leave a running container nothing tracked.
func TestWakeThatFinishesAfterTheDeleteDiscardsItsContainer(t *testing.T) {
	rt := newSlowBoot(false) // a wake is not cancellable; it must clean up itself
	m, st, root := provisionTestManager(t, rt)
	putSleepingWorkload(t, st, root, "a")

	done := wakeInBackground(m, "a")
	<-rt.started
	if err := m.DeleteProject(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	close(rt.release)
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wake err = %v, want not found", err)
	}
	if c := rt.running(); len(c) != 0 {
		t.Fatalf("containers left: %v", c)
	}
	if m.isLive("a") {
		t.Fatal("deleted workload is live")
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "p")); !os.IsNotExist(err) {
		t.Fatalf("project dir re-created by the wake (err=%v)", err)
	}
}

func TestWakeThatFinishesDuringADeleteDiscardsItsContainer(t *testing.T) {
	rt := newSlowBoot(false)
	m, st, root := provisionTestManager(t, rt)
	putSleepingWorkload(t, st, root, "a")

	done := wakeInBackground(m, "a")
	<-rt.started
	m.markDeleting("a") // a delete is under way
	close(rt.release)
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("wake err = %v, want not found", err)
	}
	if c := rt.running(); len(c) != 0 || m.isLive("a") {
		t.Fatalf("containers %v, live %v", c, m.isLive("a"))
	}
	if _, err := os.Stat(filepath.Join(root, "projects", "p", "a")); err != nil {
		t.Fatalf("the delete owns the data dir until it finishes: %v", err)
	}
	m.unmarkDeleting("a")
	if m.isDeleting("a") {
		t.Fatal("mark not cleared")
	}
}

func TestWakeWithoutADeleteGoesLive(t *testing.T) {
	rt := newSlowBoot(true)
	m, st, root := provisionTestManager(t, rt)
	putSleepingWorkload(t, st, root, "a")
	done := wakeInBackground(m, "a")
	<-rt.started
	close(rt.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !m.isLive("a") {
		t.Fatal("not live after wake")
	}
}

// The other refLock paths that start a container (start, reboot, reset,
// restore, the restart after a backup) end in the same guard as the wake.
func TestStartThatFinishesDuringADeleteDiscardsItsContainer(t *testing.T) {
	rt := newSlowBoot(false)
	m, st, root := provisionTestManager(t, rt)
	putSleepingWorkload(t, st, root, "a")

	done := make(chan error, 1)
	go func() { done <- m.StartWorkload(context.Background(), "a") }()
	<-rt.started
	m.markDeleting("a")
	close(rt.release)
	if err := <-done; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("start err = %v, want not found", err)
	}
	if c := rt.running(); len(c) != 0 || m.isLive("a") {
		t.Fatalf("containers %v, live %v", c, m.isLive("a"))
	}
	m.unmarkDeleting("a")
}

func TestProvisionConcurrencyQueuesBootsAndADeletedQueuedBootNeverStarts(t *testing.T) {
	rt := newSlowBoot(true)
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	m := New(config.Config{DataRoot: root, ProvisionConcurrency: 2}, st, rt)
	_ = st.PutProject(&store.Project{ID: "p"})
	ids := []string{"a", "b", "c", "d", "e"}
	for _, id := range ids {
		_ = st.PutWorkload(&store.Workload{ID: id, ProjectID: "p", Type: runtime.WorkloadRapidNativeDev, DataDir: filepath.Join(root, "projects", "p", id)})
		m.startProvision(id)
	}
	started := map[string]bool{}
	for len(started) < 2 {
		select {
		case id := <-rt.started:
			started[id] = true
		case <-time.After(5 * time.Second):
			t.Fatal("first two boots never started")
		}
	}
	select {
	case id := <-rt.started:
		t.Fatalf("a third boot (%s) started past the cap of 2", id)
	case <-time.After(200 * time.Millisecond):
	}

	// Delete one that is still queued: it must never reach docker.
	var queued string
	for _, id := range ids {
		if !started[id] {
			queued = id
			break
		}
	}
	if err := m.DeleteWorkload(context.Background(), queued); err != nil {
		t.Fatal(err)
	}

	close(rt.release)
	waitNoProvisions(t, m)
	for len(rt.started) > 0 {
		started[<-rt.started] = true
	}
	if started[queued] {
		t.Fatalf("deleted queued workload %s was booted", queued)
	}
	if len(started) != 4 {
		t.Fatalf("booted %v, want the 4 not deleted", started)
	}
	for id := range started {
		if w, err := st.GetWorkload(id); err != nil || w.State != runtime.StateRunning {
			t.Fatalf("%s: %+v %v", id, w, err)
		}
	}
}

func TestProvisionConcurrencyZeroMeansNoCap(t *testing.T) {
	m := New(config.Config{DataRoot: t.TempDir()}, mustStore(t), runtime.NewMockDriver())
	if m.bootSlots != nil {
		t.Fatal("ProvisionConcurrency 0 should leave boots uncapped")
	}
}

func mustStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	return st
}
