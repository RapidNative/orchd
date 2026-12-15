package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/config"
	"github.com/tinbase/tinbase-cloud/orchestrator/internal/runtime"
)

// A re-created project's database starts from its predecessor's dump: the
// archive is in the data dir before the first boot, so tinbase loads it in
// place of the seed and no empty database is ever served.
func TestCreateStartsTheDatabaseFromABackup(t *testing.T) {
	m, rt := newDumpMgr(t, config.Config{})
	rt.pristine, rt.content = false, "rows"
	b, err := m.BackupWorkload(context.Background(), "db")
	if err != nil {
		t.Fatal(err)
	}

	proj, wls, err := m.CreateProject(context.Background(), "again", "", nil, CreateOptions{RestoreBackup: b.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(wls) != 1 || wls[0].StartedFrom != b.ID {
		t.Fatalf("workloads %+v: want one database started from %s", wls, b.ID)
	}
	// In place at registration, before the (asynchronous) boot is even queued.
	fi, err := os.Stat(filepath.Join(wls[0].DataDir, dumpRestoreFile))
	if err != nil || fi.Size() == 0 {
		t.Fatalf("restore archive not in place before boot: %v", err)
	}
	if d := restoreReadyTimeout(wls[0]); d < restoreReadyFloor {
		t.Fatalf("first boot waits %s, want at least the restore floor %s", d, restoreReadyFloor)
	}
	left, _ := os.ReadDir(filepath.Join(m.cfg.DataRoot, "restore-at-create"))
	if len(left) != 0 {
		t.Fatalf("download left behind: %d files", len(left))
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if w, _ := m.store.GetWorkload(wls[0].ID); w != nil && w.State == runtime.StateRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if w, _ := m.store.GetWorkload(wls[0].ID); w.State != runtime.StateRunning || w.StartedFrom != b.ID {
		t.Fatalf("after boot: state %s started_from %q", w.State, w.StartedFrom)
	}
	_ = proj
}

// A backup that can't be had fails the create before anything exists, so the
// caller can create without it and the name is still free.
func TestCreateWithAnUnusableBackupCreatesNothing(t *testing.T) {
	m, _ := newDumpMgr(t, config.Config{})
	before := len(m.store.ListProjects())
	for _, id := range []string{"gone__20260101T000000Z.dump", "db__20260101T000000Z"} {
		proj, _, err := m.CreateProject(context.Background(), "again", "", nil, CreateOptions{RestoreBackup: id})
		if !errors.Is(err, ErrBadRestoreBackup) || proj != nil {
			t.Fatalf("%s: proj %v err %v, want ErrBadRestoreBackup and no project", id, proj, err)
		}
	}
	if got := len(m.store.ListProjects()); got != before {
		t.Fatalf("projects %d, want %d: a refused create left one behind", got, before)
	}
	left, _ := os.ReadDir(filepath.Join(m.cfg.DataRoot, "restore-at-create"))
	if len(left) != 0 {
		t.Fatalf("download left behind: %d files", len(left))
	}
}
