package manager

import (
	"context"
	"errors"
	"testing"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
)

// A caller that stopped waiting tells a restore that is still loading from one
// that failed by the workload's state, so the state from before must not stand.
func TestADatabaseIsProvisioningWhileItsRestoreLoads(t *testing.T) {
	m, rt := newDumpMgr(t, config.Config{})
	rt.pristine, rt.content = false, "rows"
	b, err := m.BackupWorkload(context.Background(), "db")
	if err != nil {
		t.Fatal(err)
	}
	_ = m.store.SetWorkloadState("db", runtime.StateFailed)

	var during runtime.State
	rt.onStart = func(ref string) error {
		w, _ := m.store.GetWorkload(ref)
		during = w.State
		return errors.New("did not boot")
	}
	if err := m.RestoreWorkloadWith(context.Background(), "db", b.ID, RestoreOptions{}); err == nil {
		t.Fatal("the restore should have failed")
	}
	if during != runtime.StateProvisioning {
		t.Fatalf("state while loading: %s, want provisioning", during)
	}
	if w, _ := m.store.GetWorkload("db"); w.State != runtime.StateFailed {
		t.Fatalf("state after the failure: %s, want failed", w.State)
	}

	rt.onStart = nil
	if err := m.RestoreWorkloadWith(context.Background(), "db", b.ID, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if w, _ := m.store.GetWorkload("db"); w.State != runtime.StateRunning {
		t.Fatalf("state after the restore: %s, want running", w.State)
	} else if w.StartedFrom != b.ID {
		t.Fatalf("started_from %q, want the restored backup %s", w.StartedFrom, b.ID)
	}
	if err := m.ResetWorkload(context.Background(), "db", nil, nil); err != nil {
		t.Fatal(err)
	}
	if w, _ := m.store.GetWorkload("db"); w.State != runtime.StateRunning || w.StartedFrom != "" {
		t.Fatalf("after a reset: state %s started_from %q, want running from the seed", w.State, w.StartedFrom)
	}
}
