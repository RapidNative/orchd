package manager

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinbase/tinbase-cloud/orchestrator/internal/store"
)

// An export gets time for the data it has to read: the flat 10 minutes killed
// the export of every database over about 700 MB.
func TestExportTimeoutScalesWithTheDataDir(t *testing.T) {
	dir := t.TempDir()
	w := &store.Workload{ID: "db", DataDir: dir}
	if got := exportTimeout(w); got != exportFloor {
		t.Fatalf("empty data dir: want the floor %s, got %s", exportFloor, got)
	}
	write := func(name string, size int64) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil { // sparse: no real bytes
			t.Fatal(err)
		}
	}
	write("storage/a.bin", 1200<<20)
	// Measured: about 0.85 s per MB of archive.
	if got, need := exportTimeout(w), 1200*850*time.Millisecond; got < need {
		t.Fatalf("1.2 GB: export may take %s, it needs about %s", got, need)
	}
	write("storage/b.bin", 100<<30)
	if got := exportTimeout(w); got != exportCap {
		t.Fatalf("huge: want the cap %s, got %s", exportCap, got)
	}
	if got := exportTimeout(&store.Workload{ID: "x"}); got != exportFloor {
		t.Fatalf("no data dir: want the floor, got %s", got)
	}
}
