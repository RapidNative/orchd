package backup

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Restoring over a tree where the workload replaced a file or folder by a
// symlink must not write through it.
func TestExtractStaysInsideOverLinks(t *testing.T) {
	src, base := t.TempDir(), t.TempDir()
	root, outside := filepath.Join(base, "workload"), filepath.Join(base, "host")
	for _, d := range []string{filepath.Join(src, "dir"), root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for p, c := range map[string]string{
		filepath.Join(src, "link"): "backup", filepath.Join(src, "dir", "new"): "backup",
		filepath.Join(outside, "secret"): "host",
	} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("link", filepath.Join(src, "kept")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := writeTarGz(&buf, src, nil); err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()

	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	_ = extractTarGz(bytes.NewReader(archive), root)
	if b, _ := os.ReadFile(filepath.Join(outside, "secret")); string(b) != "host" {
		t.Errorf("host file changed: %q", b)
	}
	if es, _ := os.ReadDir(outside); len(es) != 1 {
		t.Errorf("entries appeared outside: %v", es)
	}

	// A plain restore still brings everything back, symlinks included.
	fresh := t.TempDir()
	if err := extractTarGz(bytes.NewReader(archive), fresh); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(fresh, "kept")); err != nil || string(b) != "backup" {
		t.Errorf("restored link: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(fresh, "dir", "new")); err != nil || string(b) != "backup" {
		t.Errorf("restored file: %q, %v", b, err)
	}
}
