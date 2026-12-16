package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
)

// A database that failed while loading its backup is not booted again by a
// request: the wake answers at once, so the restore that repairs it is not
// queued behind boots that can only fail the same way.
func TestARequestDoesNotBootADatabaseWhoseBackupFailedToLoad(t *testing.T) {
	m, rt := newDumpMgr(t, config.Config{})
	w, _ := m.store.GetWorkload("db")
	archive := filepath.Join(w.DataDir, dumpRestoreFile)
	if err := os.MkdirAll(filepath.Dir(archive), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, []byte("truncated"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = m.store.SetWorkloadState("db", runtime.StateFailed)
	rt.mu.Lock()
	rt.state["db"] = runtime.StateFailed
	before := rt.starts
	rt.mu.Unlock()

	if _, err := m.EnsureRunning(context.Background(), "db"); !errors.Is(err, ErrBackupNotLoaded) {
		t.Fatalf("wake: %v, want ErrBackupNotLoaded", err)
	}
	rt.mu.Lock()
	got := rt.starts
	rt.mu.Unlock()
	if got != before {
		t.Fatalf("the database was booted %d times", got-before)
	}

	// Without the archive a failed database is an ordinary failed boot: a
	// request tries it again.
	if err := os.Remove(archive); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EnsureRunning(context.Background(), "db"); err != nil {
		t.Fatalf("wake without an archive: %v", err)
	}
}
