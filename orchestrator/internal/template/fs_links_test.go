package template

import (
	"os"
	"path/filepath"
	"testing"
)

// A workload can create symlinks in its own tree (the tree is bind-mounted into
// its container), so every host-side file operation must stay inside the root
// even when a path component, or the file itself, is a link out of it.

func linkFixture(t *testing.T) (root, outside string) {
	t.Helper()
	base := t.TempDir()
	root, outside = filepath.Join(base, "workload"), filepath.Join(base, "host")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("host"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "dir")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func hostIntact(t *testing.T, outside string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(outside, "secret"))
	if err != nil || string(b) != "host" {
		t.Errorf("file outside the workload changed: %q, %v", b, err)
	}
	es, _ := os.ReadDir(outside)
	if len(es) != 1 {
		t.Errorf("entries appeared outside the workload: %v", es)
	}
}

func TestReadFileStaysInside(t *testing.T) {
	root, _ := linkFixture(t)
	for _, p := range []string{"link", "dir/secret"} {
		if b, err := ReadFile(root, p); err == nil {
			t.Errorf("ReadFile(%s) returned %q from outside the workload", p, b)
		}
	}
}

func TestWriteFileStaysInside(t *testing.T) {
	root, outside := linkFixture(t)
	_ = WriteFile(root, "link", []byte("x"))
	_ = WriteFile(root, "dir/secret", []byte("x"))
	_ = WriteFile(root, "dir/new", []byte("x"))
	_ = WriteFile(root, "dir/sub/new", []byte("x"))
	hostIntact(t, outside)
}

func TestDeleteFileStaysInside(t *testing.T) {
	root, outside := linkFixture(t)
	_ = DeleteFile(root, "dir/secret")
	hostIntact(t, outside)
}

func TestDeltaStaysInside(t *testing.T) {
	root, outside := linkFixture(t)
	_ = applyDelta(root, map[string][]byte{"link": []byte("x"), "dir/new": []byte("x")}, []string{"dir/secret"})
	hostIntact(t, outside)
}

func TestOrdinaryFileOpsStillWork(t *testing.T) {
	root, _ := linkFixture(t)
	if err := WriteFile(root, "/a/b/c.txt", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(root, "a/b/c.txt", []byte("2")); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFile(root, "a/b/c.txt"); err != nil || string(b) != "2" {
		t.Fatalf("read back %q, %v", b, err)
	}
	if err := DeleteFile(root, "a"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteFile(root, "a/b/never-there"); err != nil {
		t.Errorf("deleting a missing path should be a no-op: %v", err)
	}
}

// Rebuilding a tree over existing data (a restore with refreshed files) writes
// the image's own paths, any of which the workload may have replaced by a link.
func TestRebuildOverLinksStaysInside(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "link"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "dir", "new"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}

	root, outside := linkFixture(t)
	_ = copyTree(src, root, nil)
	hostIntact(t, outside)

	tgz := filepath.Join(t.TempDir(), "base.tar.gz")
	f, err := os.Create(tgz)
	if err != nil {
		t.Fatal(err)
	}
	if err := Bundle(src, nil, f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	root, outside = linkFixture(t)
	_ = Untar(tgz, root)
	hostIntact(t, outside)
}
