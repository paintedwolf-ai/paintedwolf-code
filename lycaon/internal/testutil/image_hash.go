package testutil

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// HashPath hashes a fixture file or a fixture directory.
func HashPath(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return hashImageFile(path)
	}
	return HashTree(path)
}

// HashTree computes a deterministic SHA-256 digest over all regular files
// beneath root, ordered by slash-normalized relative path.
func HashTree(root string) (string, error) {
	var rels []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink in immutable image tree: %s", p)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)

	outer := sha256.New()
	for _, rel := range rels {
		digest, err := hashImageFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return "", fmt.Errorf("hash %s: %w", rel, err)
		}
		_, _ = io.WriteString(outer, rel)
		_, _ = outer.Write([]byte{0})
		_, _ = io.WriteString(outer, digest)
		_, _ = outer.Write([]byte{'\n'})
	}
	return hex.EncodeToString(outer.Sum(nil)), nil
}

func hashImageFile(path string) (string, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- the caller supplies a test fixture path.
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
