package modelstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
)

// Audit hashes the pinned revision. The caller must retain its lease until completion.
func (l *Lease) Audit(ctx context.Context) error {
	return l.audit(ctx, nil)
}

// AuditFiles verifies a named subset of the signed payload before reading it.
func (l *Lease) AuditFiles(ctx context.Context, names ...string) error {
	return l.audit(ctx, names)
}

func (l *Lease) audit(ctx context.Context, names []string) (resultErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if l == nil || l.lock == nil {
		return errors.New("modelstore: audit requires a revision lease")
	}
	if _, err := l.lock.Stat(); err != nil {
		return fmt.Errorf("modelstore: audit lease: %w", err)
	}
	root, err := os.OpenRoot(l.Dir)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	files := manifestFiles(l.Manifest)
	if names != nil {
		subset := make(map[string]Artifact, len(names))
		for _, name := range names {
			artifact, ok := files[name]
			if !ok {
				return fmt.Errorf("modelstore: missing signed file %s", name)
			}
			subset[name] = artifact
		}
		files = subset
	}
	for name, artifact := range files {
		if err := auditFile(ctx, root, name, artifact); err != nil {
			return fmt.Errorf("modelstore: audit %s: %w", name, err)
		}
	}
	return nil
}

func auditFile(ctx context.Context, root *os.Root, name string, artifact Artifact) (resultErr error) {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != artifact.Bytes {
		return errors.New("payload shape differs from manifest")
	}
	f, err := openBoundedFile(root, name, artifact.Bytes)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, f.Close()) }()
	return verifyReader(contextReader{ctx: ctx, reader: f}, artifact)
}

func verifyReader(r io.Reader, artifact Artifact) error {
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(r, artifact.Bytes+1))
	if err != nil {
		return err
	}
	if n != artifact.Bytes || hex.EncodeToString(hash.Sum(nil)) != artifact.Digest {
		return errors.New("payload content differs from manifest")
	}
	return nil
}
