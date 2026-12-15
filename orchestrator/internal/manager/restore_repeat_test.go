package manager

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
)

// A caller that stopped waiting for a restore asks for it again. The second
// request must not wipe what the app wrote to the restored database meanwhile.
func TestTheSameRestoreAskedAgainDoesNotWipeTheDatabase(t *testing.T) {
	m, rt := newDumpMgr(t, config.Config{})
	rt.pristine, rt.content = false, "rows"
	b, err := m.BackupWorkload(context.Background(), "db")
	if err != nil {
		t.Fatal(err)
	}
	opts := RestoreOptions{RefreshFiles: true, Delta: map[string][]byte{"a.sql": []byte("one")}}
	if err := m.RestoreWorkloadWith(context.Background(), "db", b.ID, opts); err != nil {
		t.Fatal(err)
	}
	w, _ := m.store.GetWorkload("db")
	written := filepath.Join(w.DataDir, "written-after-restore")
	if err := os.WriteFile(written, []byte("new rows"), 0o600); err != nil {
		t.Fatal(err)
	}
	starts := rt.starts

	// The retry: same backup, same files.
	if err := m.RestoreWorkloadWith(context.Background(), "db", b.ID, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(written); err != nil {
		t.Fatalf("the repeated restore wiped the database: %v", err)
	}
	if rt.starts != starts {
		t.Fatalf("the repeated restore restarted the database (%d starts, was %d)", rt.starts, starts)
	}

	// Different files, a forced one, or one long after, are new requests: they run.
	other := RestoreOptions{RefreshFiles: true, Delta: map[string][]byte{"a.sql": []byte("two")}}
	if _, ok := recentlyRestored(w, b.ID, other, time.Now()); ok {
		t.Fatal("a restore with different files was taken for a repeat")
	}
	if _, ok := recentlyRestored(w, b.ID, opts, time.Now().Add(restoreRepeatWindow+time.Minute)); ok {
		t.Fatal("a restore asked long after the first was taken for a repeat")
	}
	if _, ok := recentlyRestored(w, "other__20260101T000000Z.dump", opts, time.Now()); ok {
		t.Fatal("another backup was taken for a repeat")
	}
	forced := opts
	forced.Force = true
	if err := m.RestoreWorkloadWith(context.Background(), "db", b.ID, forced); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(written); err == nil {
		t.Fatal("a forced restore did not replace the database")
	}
}
