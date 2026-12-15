package shell

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// Transfer stays with the host review, separate from the ordinary SQLite
// artifact. The signing key must be scoped to the authorized session.
type Transfer struct {
	Sources            []Source
	RootID, Table, Tag string
	Generation         int64
}

// Verified authenticates the metadata and image before exposing either.
func (t Transfer) Verified(data []byte, key [32]byte) bool {
	if key == [32]byte{} || len(data) == 0 || len(data) > ImageBytes {
		return false
	}
	tag, err := transferTag(t, data, key)
	return err == nil && hmac.Equal([]byte(tag), []byte(t.Tag))
}

func transferTag(t Transfer, data []byte, key [32]byte) (string, error) {
	t.Tag = ""
	header, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("howl table transfer v1\x00"))
	mac.Write(header)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Export is callable by the host's reviewed file owner only. The writer is
// a staged destination. Its owner rechecks authority at final publication.
func Export(ctx context.Context, in Invocation, table string, output io.Writer, key [32]byte) (Transfer, error) {
	var t Transfer
	if key == [32]byte{} || output == nil {
		return t, errors.New("missing export authority")
	}
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if _, err := s.store.c.ExecContext(ctx, "BEGIN"); err != nil {
			return err
		}
		if err := s.store.pin(ctx); err != nil {
			return err
		}
		release, err := in.Budget.Reserve(ctx, s.store.leases["main"].RootID, 3*ImageBytes)
		if err != nil {
			return err
		}
		defer release()
		b, deps, err := s.store.snapshotTable(ctx, table)
		if err != nil {
			return err
		}
		if _, err := s.store.c.ExecContext(ctx, "COMMIT"); err != nil {
			return err
		}
		t = Transfer{Sources: deps.ordered(), RootID: s.store.leases["main"].RootID, Table: table, Generation: s.store.generations["main"]}
		t.Tag, err = transferTag(t, b, key)
		if err != nil {
			return err
		}
		if err := s.approve(ctx, Write{Sources: t.Sources, SQL: "EXPORT " + quote(table) + " " + t.Tag, RootID: t.RootID, Generation: t.Generation, Objects: []string{table}}); err != nil {
			return err
		}
		for len(b) > 0 {
			if err := s.store.authorize(ctx, deps); err != nil {
				return err
			}
			n := min(32<<10, len(b))
			written, err := output.Write(b[:n])
			if err != nil {
				return err
			}
			if written != n {
				return io.ErrShortWrite
			}
			b = b[n:]
		}
		return s.store.authorize(ctx, deps)
	})
	if err != nil {
		return Transfer{}, err
	}
	return t, nil
}

// Import is create-only. A worker result cannot overwrite a parent's table.
// Bind the reviewed transfer and destination generation into write admission.
func Import(ctx context.Context, in Invocation, input io.Reader, key [32]byte, t Transfer, expectedGeneration int64) (Result, error) {
	if key == [32]byte{} || input == nil {
		return Result{Status: 1}, errors.New("missing import authority")
	}
	return runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		if s.store.generations["main"] != expectedGeneration {
			return errors.New("stale import generation")
		}
		release, err := in.Budget.Reserve(ctx, s.store.leases["main"].RootID, ImageBytes+1)
		if err != nil {
			return err
		}
		defer release()
		b := make([]byte, ImageBytes+1)
		n, err := io.ReadFull(input, b)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return err
		}
		b = b[:n]
		if !t.Verified(b, key) {
			return errors.New("unverified transfer")
		}
		if s.store.policy.Reserved(t.Table) {
			return errors.New("reserved destination")
		}
		p := &admit.Plan{SQL: "IMPORT " + quote(t.Table) + " " + t.Tag, Writes: map[admit.Object]bool{{DB: "main", Name: admit.Fold(t.Table)}: true}}
		releaseImage, err := in.Budget.Reserve(ctx, s.store.leases["main"].RootID, int64(2*len(b)))
		if err != nil {
			return err
		}
		defer releaseImage()
		if err := s.store.withImage(ctx, b, func(ctx context.Context, c *sql.Conn) error {
			m, deps, err := s.store.readManifest(ctx, c)
			if err != nil {
				return err
			}
			if m.RootID != t.RootID || m.Generation != t.Generation || admit.Fold(m.Table) != admit.Fold(t.Table) {
				return errors.New("transfer scope mismatch")
			}
			var collision bool
			if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name=? COLLATE NOCASE)", m.Table).Scan(&collision); err != nil {
				return err
			}
			if collision {
				return errors.New("transfer destination unavailable")
			}
			if _, err := s.beginWrite(ctx, p, deps); err != nil {
				return err
			}
			return s.restoreImage(ctx, c, m, deps)
		}); err != nil {
			return err
		}
		return s.finish(ctx, "COMMIT")
	})
}

func (s *workspaceStore) readManifest(ctx context.Context, c *sql.Conn) (imageManifest, proof, error) {
	var m imageManifest
	var value string
	if err := c.QueryRowContext(ctx, "SELECT value FROM main.howl_manifest").Scan(&value); err != nil {
		return m, nil, err
	}
	if err := json.Unmarshal([]byte(value), &m); err != nil || m.Schema != schema.Digest() || m.RootID == "" || m.Table == "" || s.policy.Reserved(m.Table) {
		return m, nil, errors.New("incompatible table manifest")
	}
	deps := proof{}
	deps.add(Source{Root: m.RootID, Relation: "workspace"})
	for _, src := range m.Sources {
		deps.add(src)
	}
	return m, deps, s.authorize(ctx, deps)
}

func (s *session) restoreImage(ctx context.Context, c *sql.Conn, m imageManifest, deps proof) error {
	p, err := copyTable(ctx, c, s.store.c, m.Table, s.store.policy)
	if err != nil {
		return err
	}
	return s.recordTransfer(ctx, p, deps)
}
func (s *session) recordTransfer(ctx context.Context, p *admit.Plan, deps proof) error {
	s.store.tx.mark(deps)
	if deps.reason() != "" {
		s.result.Partial = true
	}
	s.result.Evidence = append(s.result.Evidence, deps.ordered()...)
	return s.store.record(ctx, p, deps)
}

func runTransfer(ctx context.Context, in Invocation, fn func(context.Context, *session) error) (result Result, err error) {
	defer func() {
		if err != nil {
			result.Status = 1
		} else if result.Partial {
			result.Status = 3
		}
	}()
	if in.Stderr == nil {
		in.Stderr = io.Discard
	}
	if len(in.Args) != 1 || in.OperationID == "" {
		return result, errors.New("expected one reviewed database")
	}
	s, err := openWorkspace(ctx, in, in.Args[0], false)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, s.close(ctx)) }()
	if s.store.policy.ReadOnly {
		return result, errors.New("read-only database")
	}
	err = sqlconn.Meter(ctx, s.store.c, sqlconn.StorageDeadline, func(ctx context.Context) error { return fn(ctx, s) })
	return s.result, err
}
