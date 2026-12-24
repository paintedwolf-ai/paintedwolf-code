package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Detached seals stay in the session ledger. Only the ordinary single-table
// SQLite file leaves the session. Purging removes its import authority.
const sealsSchema = `
 CREATE TABLE IF NOT EXISTS archive_seals (
   owner TEXT NOT NULL, digest BLOB NOT NULL, secret BLOB NOT NULL CHECK(length(secret)=32),
   descriptor BLOB NOT NULL, PRIMARY KEY(owner,digest)
 );`

type ArchiveRequest struct {
	Action, Mode, Table, OperationID, Digest string
	Generation                               int64
	Image                                    []byte
}
type ArchiveReview struct {
	release                      func()
	committed                    bool
	Generation, SourceGeneration int64
	Tables, Roots                []string
	PriorRows                    map[string]int64
	Sources                      []shell.Source
	Digest                       string
	Partial                      bool
	Image                        []byte
}

// Settle reports a failure met while delivering the review. Once the operation
// is saved, no such failure says otherwise.
func (a *ArchiveReview) Settle(err error) error {
	if a.committed {
		return Unconfirmed(err)
	}
	return err
}

// Close releases any exported image once its receiver has handed it off.
func (a *ArchiveReview) Close() {
	if a.release != nil {
		a.release()
		a.release = nil
		a.Image = nil
	}
}

func (f *Frame) seal(ctx context.Context, keys []string, image []byte, key *[32]byte, transfer *shell.Transfer, write bool) error {
	scope := f.area.scope
	owner := opaque("archive-v1", scope.Project, scope.Session, scope.Actor, scope.Principal)
	hash := sha256.Sum256(image)
	err := f.ledgerAccess(ctx, keys, write, func(tx *sql.Tx) error {
		if write {
			if _, err := tx.ExecContext(ctx, sealsSchema); err != nil {
				return err
			}
			descriptor, err := json.Marshal(transfer)
			if err != nil {
				return err
			}
			if len(descriptor) > 32768 {
				return shell.ErrQuota
			}
			// Refuse new seals at capacity instead of silently invalidating an
			// earlier portable file. A repeated identical export occupies one row.
			if _, err = tx.ExecContext(ctx, "DELETE FROM archive_seals WHERE owner=? AND digest=?", owner, hash[:]); err != nil {
				return err
			}
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM archive_seals").Scan(&count); err != nil {
				return err
			}
			if count >= 256 {
				return shell.ErrQuota
			}
			_, err = tx.ExecContext(ctx, "INSERT INTO archive_seals VALUES(?,?,?,?)", owner, hash[:], key[:], descriptor)
			return err
		}
		var secret, descriptor []byte
		if err := tx.QueryRowContext(ctx, "SELECT secret,descriptor FROM archive_seals WHERE owner=? AND digest=? AND length(descriptor)<=32768", owner, hash[:]).Scan(&secret, &descriptor); err != nil {
			return err
		}
		if len(secret) != len(key) {
			return corrupt("invalid archive seal")
		}
		if json.Unmarshal(descriptor, transfer) != nil {
			return corrupt("invalid archive seal")
		}
		copy(key[:], secret)
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnavailable
	}
	if err != nil {
		return err
	}
	if !transfer.Verified(image, *key) {
		return ErrUnavailable
	}
	return nil
}

// ErrConflict reports that an operation_id was already committed for a
// different request binding.
var ErrConflict = errors.New("operation identity conflict")

// committedArchive finds the result of an operation that already committed.
func committedArchive(ctx context.Context, in shell.Invocation, digest string) (ArchiveReview, bool, error) {
	commits, err := shell.Receipt(ctx, in)
	if len(commits) == 1 {
		return ArchiveReview{committed: true, Generation: commits[0].Generation, Partial: commits[0].Partial, Digest: digest}, true, nil
	}
	if errors.Is(err, shell.ErrOperationConflict) {
		return ArchiveReview{}, false, ErrConflict
	}
	if err == nil && len(commits) != 0 {
		err = corrupt("invalid transfer receipt")
	}
	return ArchiveReview{}, false, err
}

// Archive returns a review of the exact operation before any file release,
// table copy or restoration. Only a separate apply bound to that review may
// publish. Check never initiates a transfer, even with a valid apply digest.
func (f *Frame) Archive(ctx context.Context, e Entry, budget relation.Budget, req ArchiveRequest) (ArchiveReview, error) {
	var out ArchiveReview
	in, err := f.ReviewOperand(e, budget, true)
	if err != nil {
		return out, err
	}
	if req.OperationID == "" || req.Generation < 0 || req.Mode != "inspect" && req.Mode != "apply" && req.Mode != "check" || req.Mode == "inspect" && req.Digest != "" || req.Mode != "inspect" && len(req.Digest) != 64 {
		return out, ErrUnavailable
	}
	in.OperationID = "archive:" + req.OperationID
	in.Binding = opaque(req.Action, e.Key, req.Digest, fmt.Sprint(req.Generation))
	if req.Mode != "inspect" && req.Action != "export" {
		if prior, found, err := committedArchive(ctx, in, req.Digest); found || err != nil {
			return prior, err
		}
	}
	if req.Mode == "check" {
		return out, ErrNoReceipt
	}
	if (req.Action == "import") != (len(req.Image) > 0) || len(req.Image) > shell.ImageBytes || (req.Action == "export") != (req.Table != "") {
		return out, ErrUnavailable
	}
	meta, err := shell.Inspect(ctx, in)
	if err != nil {
		return out, err
	}
	if meta.Generation != req.Generation {
		return out, ErrStale
	}
	out.Generation = meta.Generation
	out.Roots = []string{e.Key}
	var transfer shell.Transfer
	var secret [32]byte
	var result shell.Result
	var image []byte
	var retain func()
	review := func(content string) error {
		for _, src := range out.Sources {
			out.Roots = append(out.Roots, src.Root)
			out.Partial = out.Partial || src.Reason != ""
		}
		slices.Sort(out.Roots)
		out.Roots = slices.Compact(out.Roots)
		data, err := json.Marshal(out)
		if err != nil {
			return err
		}
		out.Digest = opaque("archive-review-v1", req.Action, req.OperationID, e.Key, content, string(data))
		if req.Mode == "apply" && req.Digest != out.Digest {
			return ErrStale
		}
		return nil
	}
	switch req.Action {
	case "export", "import":
		if req.Action == "export" {
			if meta.Generation == 0 {
				return out, ErrUnavailable
			}
			if _, err := rand.Read(secret[:]); err != nil {
				return out, err
			}
			release, err := budget.Reserve(ctx, e.Key, shell.ImageBytes)
			if err != nil {
				return ArchiveReview{}, err
			}
			defer func() {
				if out.release == nil {
					release()
				}
			}()
			retain = release
			buf := bytes.NewBuffer(make([]byte, 0, shell.ImageBytes))
			in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
				if w.RootID != e.Key || w.Generation != req.Generation || !slices.Equal(w.Objects, []string{req.Table}) {
					return ErrStale
				}
				return ctx.Err()
			}
			transfer, err = shell.Export(ctx, in, req.Table, buf, secret)
			if err != nil {
				return ArchiveReview{}, err
			}
			image = buf.Bytes()
		} else {
			image = req.Image
			if err := f.seal(ctx, out.Roots, image, &secret, &transfer, false); err != nil {
				return ArchiveReview{}, err
			}
		}
		out.Tables = []string{transfer.Table}
		out.SourceGeneration = transfer.Generation
		out.Sources = transfer.Sources
		out.Roots = append(out.Roots, transfer.RootID)
		if err := review(fmt.Sprintf("%x", sha256.Sum256(image))); err != nil {
			return ArchiveReview{}, err
		}
		if req.Mode == "apply" {
			if req.Action == "export" {
				if err := f.seal(ctx, out.Roots, image, &secret, &transfer, true); err != nil {
					return ArchiveReview{}, err
				}
				out.Image = image
			} else {
				in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
					if w.RootID != e.Key || w.Generation != req.Generation || w.Destructive || len(w.Objects) != 1 {
						return ErrStale
					}
					return ctx.Err()
				}
				result, err = shell.Import(ctx, in, bytes.NewReader(image), secret, transfer, req.Generation)
			}
		}
	case "restore":
		if req.Generation == 0 {
			return ArchiveReview{}, ErrUnavailable
		}
		stop := errors.New("inspection complete")
		in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
			if w.RootID != e.Key || w.Generation != req.Generation || !w.Destructive {
				return ErrStale
			}
			out.Tables, out.PriorRows, out.Sources = w.Objects, w.PriorRows, w.Sources
			if err := review(w.Digest); err != nil {
				return err
			}
			if req.Mode == "inspect" {
				return stop
			}
			return ctx.Err()
		}
		result, err = shell.Restore(ctx, in, req.Generation)
		if req.Mode == "inspect" && errors.Is(err, stop) {
			err = nil
		}
	default:
		return ArchiveReview{}, ErrUnavailable
	}
	if len(result.Commits) == 1 {
		c := result.Commits[0]
		return ArchiveReview{committed: true, Generation: c.Generation, Partial: c.Partial, Digest: req.Digest}, nil
	}
	if err != nil {
		return ArchiveReview{}, err
	}
	if req.Action != "export" && req.Mode == "apply" || out.Digest == "" {
		return ArchiveReview{}, ErrUnavailable
	}
	if err := f.Guard(ctx, out.Roots, ctx.Err); err != nil {
		return ArchiveReview{}, err
	}
	if len(out.Image) > 0 {
		out.release = retain
	}
	return out, nil
}
