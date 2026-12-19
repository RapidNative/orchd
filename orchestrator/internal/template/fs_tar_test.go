package template

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// TestBundleThenMaterializeFromTar is the boot-from-image round-trip: freeze a
// template tree to a tarball, then restore it into a workload dir with a delta
// overlaid and a tombstone applied.
func TestBundleThenMaterializeFromTar(t *testing.T) {
	base := t.TempDir()
	mustWrite(t, filepath.Join(base, "orchd.json"), `{"name":"x"}`)
	mustWrite(t, filepath.Join(base, "api", "index.js"), "console.log('base')")
	mustWrite(t, filepath.Join(base, "README.md"), "keep me")
	// node_modules must be excluded from the frozen tarball.
	mustWrite(t, filepath.Join(base, "node_modules", "junk.js"), "nope")

	tarPath := filepath.Join(t.TempDir(), "base.tar.gz")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := Bundle(base, nil, f); err != nil {
		t.Fatal(err)
	}
	f.Close()

	dest := t.TempDir()
	// One text overlay and one binary overlay (invalid UTF-8) — binary deltas
	// must survive byte-identical.
	binary := []byte{0xFF, 0xFE, 0x00, 0x89, 'P', 'N', 'G', 0x0D}
	delta := map[string][]byte{
		"api/index.js":   []byte("console.log('delta')"),
		"assets/img.png": binary,
	}
	deleted := []string{"README.md"}
	if err := MaterializeFromTar(tarPath, dest, delta, deleted); err != nil {
		t.Fatal(err)
	}

	// Binary delta round-trips byte-identical.
	if got, err := os.ReadFile(filepath.Join(dest, "assets", "img.png")); err != nil || !bytes.Equal(got, binary) {
		t.Fatalf("binary delta corrupted: %v %v", got, err)
	}

	// Delta wins over the base file.
	if got := readFile(t, filepath.Join(dest, "api", "index.js")); got != "console.log('delta')" {
		t.Fatalf("delta not applied: %q", got)
	}
	// Tombstoned file is gone.
	if _, err := os.Stat(filepath.Join(dest, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("tombstone not applied: %v", err)
	}
	// Base file with no delta survives.
	if got := readFile(t, filepath.Join(dest, "orchd.json")); got != `{"name":"x"}` {
		t.Fatalf("base file lost: %q", got)
	}
	// node_modules never entered the tarball.
	if _, err := os.Stat(filepath.Join(dest, "node_modules")); !os.IsNotExist(err) {
		t.Fatal("node_modules leaked into the image")
	}
}

// TestUntarRejectsTraversal ensures a hostile tar entry can't escape destDir:
// "../" stops at the root, so the entry lands inside destDir.
func TestUntarRejectsTraversal(t *testing.T) {
	base := t.TempDir()
	tgz := filepath.Join(base, "evil.tar.gz")
	f, err := os.Create(tgz)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "../../escape", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gz.Close()
	f.Close()

	dest := filepath.Join(base, "a", "b")
	if err := Untar(tgz, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "escape")); err != nil {
		t.Errorf("entry should land inside the destination: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "escape")); !os.IsNotExist(err) {
		t.Errorf("entry escaped the destination")
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(bytes.TrimRight(b, "\n"))
}
