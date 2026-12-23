package watch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Bound the walk itself, including directories and unselected names. All file
// reads are relative to the grant, including when an entry changes during scan.
func scanBoundedManifest(ctx context.Context, rootPath, selector, glob string) (map[string]string, bool, string, error) {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, false, "", err
	}
	defer func() { _ = root.Close() }()
	selector = path.Clean(strings.TrimSpace(selector))
	files := make(map[string]string)
	remaining := int64(MaxReconcileBytes)
	queue := []string{selector}
	for i := 0; i < len(queue); i++ {
		if err := ctx.Err(); err != nil {
			return nil, false, "", err
		}
		name := queue[i]
		local := filepath.FromSlash(name)
		info, err := root.Lstat(local)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, false, "", err
		}
		if info.IsDir() {
			children, err := readManifestNames(root, local, MaxReconcileFiles+2-len(queue))
			if err != nil {
				return nil, false, "", err
			}
			for _, child := range children {
				if child != ".git" {
					queue = append(queue, path.Join(name, child))
				}
			}
			if len(queue) > MaxReconcileFiles+1 {
				return nil, true, "file_budget_exceeded", nil
			}
			continue
		}
		if !selectorMatchesRelPath(name, selector, glob) {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := root.Readlink(local)
			if err != nil {
				return nil, false, "", err
			}
			if !linkWithinRoot(rootPath, local, target) {
				if name == selector {
					return nil, false, "", fmt.Errorf("symlink selector points outside authorized root")
				}
				continue
			}
			files[name] = "link:" + target
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if info.Size() > remaining {
			return nil, true, "byte_budget_exceeded", nil
		}
		digest, n, err := readManifestFile(root, local, remaining)
		if err != nil {
			return nil, false, "", err
		}
		remaining -= n
		if remaining < 0 {
			return nil, true, "byte_budget_exceeded", nil
		}
		files[name] = digest
	}
	return files, false, "", nil
}

func readManifestNames(root *os.Root, name string, limit int) ([]string, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	// Reserve one extra entry for a skipped .git directory.
	names, err := f.Readdirnames(limit + 1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return names, err
}

func readManifestFile(root *os.Root, name string, remaining int64) (string, int64, error) {
	f, err := root.Open(name)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !st.Mode().IsRegular() {
		return "", 0, fmt.Errorf("file changed during watch scan")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, remaining+1))
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), n, err
}

func linkWithinRoot(base, local, dest string) bool {
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(base, filepath.Dir(local), dest)
	}
	if resolved, err := filepath.EvalSymlinks(dest); err == nil {
		realRoot, err := filepath.EvalSymlinks(base)
		if err != nil {
			return false
		}
		base, dest = realRoot, resolved
	}
	rel, err := filepath.Rel(base, dest)
	return err == nil && filepath.IsLocal(rel)
}
