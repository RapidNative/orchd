package manager

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/store"
)

// A database with a dump waiting to load gets a boot wait sized to the dump,
// not the 90s of a plain boot (2026-12-11: a 227 MB restore missed 90s on a
// busy box and was replaced by an empty database).
func TestRestoreReadyTimeoutScalesWithTheDump(t *testing.T) {
	dir := t.TempDir()
	w := &store.Workload{ID: "db1", DataDir: dir}
	if got := restoreReadyTimeout(w); got != 0 {
		t.Fatalf("no dump waiting: want 0, got %s", got)
	}
	file := filepath.Join(dir, dumpRestoreFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(size int64) {
		t.Helper()
		f, err := os.Create(file)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil { // sparse: no real bytes
			t.Fatal(err)
		}
	}
	write(10 << 10)
	if got := restoreReadyTimeout(w); got != restoreReadyFloor {
		t.Fatalf("small dump: want the floor %s, got %s", restoreReadyFloor, got)
	}
	write(227 << 20)
	if got, want := restoreReadyTimeout(w), restoreReadyFloor+227*restoreReadyPerMB; got != want {
		t.Fatalf("227 MB dump: want %s, got %s", want, got)
	}
	// Measured on the box: about 1.7 s per MB. A 2 GB dump must get at least that.
	write(2 << 30)
	if got, need := restoreReadyTimeout(w), 2048*1700*time.Millisecond; got < need {
		t.Fatalf("2 GB dump: waits %s, loading takes about %s", got, need)
	}
	write(100 << 30)
	if got := restoreReadyTimeout(w); got != restoreReadyCap {
		t.Fatalf("huge dump: want the cap %s, got %s", restoreReadyCap, got)
	}
	if restoreReadyFloor <= 90*time.Second {
		t.Fatal("the floor must be above a plain boot's 90s")
	}
	if got := restoreReadyTimeout(&store.Workload{ID: "x"}); got != 0 {
		t.Fatalf("no data dir: want 0, got %s", got)
	}
}
