package template

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// alwaysSkip are never included in a base bundle / materialized copy — deps and
// VCS metadata are regenerated (npm install) or irrelevant.
var alwaysSkip = []string{"node_modules", ".git"}

func skipSet(extra []string) map[string]bool {
	s := map[string]bool{}
	for _, e := range append(append([]string{}, alwaysSkip...), extra...) {
		s[e] = true
	}
	return s
}

// Materialize builds a workload's working tree: copy the base (minus skipped
// dirs), then apply the delta (write files, remove tombstones). This is the
// base + delta the project runs from. Delta contents are raw bytes so binary
// files (images, fonts) survive intact.
func Materialize(baseDir, destDir string, exclude []string, delta map[string][]byte, deleted []string) error {
	if err := copyTree(baseDir, destDir, skipSet(exclude)); err != nil {
		return err
	}
	return applyDelta(destDir, delta, deleted)
}

// applyDelta overlays delta files onto a materialized tree and removes
// tombstoned paths. Unsafe paths are skipped: ones that climb out of the tree,
// and ones a symlink in the tree would lead out of it.
func applyDelta(destDir string, delta map[string][]byte, deleted []string) error {
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for path, content := range delta {
		if err := writeIn(root, path, content); err != nil && !errors.Is(err, errOutside) {
			return err
		}
	}
	for _, path := range deleted {
		_ = removeIn(root, path)
	}
	return nil
}

// errOutside reports a path that would land outside the workload's tree.
var errOutside = errors.New("path leaves the workload's tree")

// relIn turns a caller's path into one relative to the root ("" for the root
// itself). Climbing out is impossible: ".." stops at the root.
func relIn(rel string) string {
	return strings.TrimPrefix(filepath.Clean("/"+rel), "/")
}

// leavesRoot reports whether a symlink on rel's path (any parent, or rel itself)
// resolves outside the root. os.Root refuses these too; this only tells that
// refusal apart from an ordinary I/O error.
func leavesRoot(root *os.Root, rel string) bool {
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return true
	}
	p := base
	for _, part := range strings.Split(rel, "/") {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if err != nil {
			return false // nothing further exists
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return true // dangling: its target can't be shown to be inside
		}
		if real != base && !strings.HasPrefix(real, base+string(os.PathSeparator)) {
			return true
		}
		p = real
	}
	return false
}

// writeIn writes a file under root, creating parents. The workload can plant
// symlinks in its own tree, so the write goes through os.Root, which never
// follows one out, even if it is swapped in mid-write.
func writeIn(root *os.Root, rel string, content []byte) error {
	rel = relIn(rel)
	if rel == "" {
		return os.ErrPermission
	}
	err := root.MkdirAll(filepath.Dir(rel), 0o755)
	if err == nil {
		err = root.WriteFile(rel, content, 0o644)
	}
	if err != nil && leavesRoot(root, rel) {
		return fmt.Errorf("%q: %w", rel, errOutside)
	}
	return err
}

// createIn opens a file under root for writing. A symlink already in its place is
// replaced, not followed.
func createIn(root *os.Root, rel string, mode os.FileMode) (*os.File, error) {
	if fi, err := root.Lstat(rel); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := root.Remove(rel); err != nil {
			return nil, err
		}
	}
	return root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode.Perm())
}

// removeIn removes a file or dir under root. A symlink is removed, not followed.
func removeIn(root *os.Root, rel string) error {
	rel = relIn(rel)
	if rel == "" {
		return os.ErrPermission
	}
	return root.RemoveAll(rel)
}

// ListFiles returns the base's file paths (relative, sorted), skipping excluded
// dirs — a browsable manifest of the template.
func ListFiles(baseDir string, exclude []string) ([]string, error) {
	skip := skipSet(exclude)
	var out []string
	err := filepath.WalkDir(baseDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != baseDir && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(baseDir, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	return out, err
}

// ReadFile reads a single file under baseDir, never one outside it.
func ReadFile(baseDir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel = relIn(rel)
	if rel == "" {
		return nil, os.ErrNotExist
	}
	return root.ReadFile(rel)
}

// WriteFile writes a file under baseDir (creating parents), never outside it.
func WriteFile(baseDir, rel string, content []byte) error {
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return writeIn(root, rel, content)
}

// DeleteFile removes a file/dir under baseDir, never outside it.
func DeleteFile(baseDir, rel string) error {
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer root.Close()
	return removeIn(root, rel)
}

// Bundle writes a tar.gz of the base (minus excluded dirs) — for the browser to
// hydrate its VFS, or ORCHD to seed a workload.
func Bundle(baseDir string, exclude []string, w io.Writer) error {
	skip := skipSet(exclude)
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(baseDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != baseDir && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(baseDir, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		f.Close()
		return err
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// MaterializeFromTar builds a workload's working tree from a frozen image
// tarball (base.tar.gz) instead of a live template dir: extract the tar, then
// apply the delta (write files, remove tombstones). This is the boot-from-image
// path — local/process drivers restore the exact frozen tree, then overlay the
// per-project delta on top.
func MaterializeFromTar(tarPath, destDir string, delta map[string][]byte, deleted []string) error {
	if err := Untar(tarPath, destDir); err != nil {
		return err
	}
	return applyDelta(destDir, delta, deleted)
}

// Untar extracts a tar.gz into destDir (path-traversal safe).
func Untar(tarPath, destDir string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		p := relIn(hdr.Name)
		if p == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(p, 0o755); err != nil {
				return err
			}
		default:
			if err := root.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			out, err := createIn(root, p, os.FileMode(hdr.Mode))
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		}
	}
}

// copyTree recursively copies src to dst, skipping directories named in skip.
func copyTree(src, dst string, skip map[string]bool) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	return filepath.WalkDir(src, func(p string, de os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if de.IsDir() {
			if rel != "." && skip[de.Name()] {
				return filepath.SkipDir
			}
			return root.MkdirAll(rel, 0o755)
		}
		if skip[de.Name()] {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		info, _ := in.Stat()
		if err := root.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
			return err
		}
		out, err := createIn(root, rel, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
