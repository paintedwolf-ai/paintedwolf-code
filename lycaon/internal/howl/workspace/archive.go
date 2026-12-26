package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Each exporter in a chat seals its files with one key. Purging the chat's
// folder drops the key, and with it every import of its files.
const archiveKeysSchema = `
 CREATE TABLE IF NOT EXISTS archive_keys (owner TEXT PRIMARY KEY, secret BLOB NOT NULL CHECK(length(secret)=32));`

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

// archiveKey reads the exporter's key, or keeps a new one when create is set.
// The key is zero when nothing was exported yet.
func (f *Frame) archiveKey(ctx context.Context, keys []string, create bool) ([32]byte, error) {
	var key [32]byte
	scope := f.area.scope
	owner := opaque("archive-v1", scope.Project, scope.Session, scope.Actor, scope.Principal)
	err := f.ledgerAccess(ctx, keys, create, func(tx *sql.Tx) error {
		if create {
			if _, err := tx.ExecContext(ctx, archiveKeysSchema); err != nil {
				return err
			}
			var fresh [32]byte
			if _, err := rand.Read(fresh[:]); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO archive_keys VALUES(?,?)", owner, fresh[:]); err != nil {
				return err
			}
		}
		var kept bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='archive_keys')").Scan(&kept); err != nil || !kept {
			return err
		}
		var secret []byte
		err := tx.QueryRowContext(ctx, "SELECT secret FROM archive_keys WHERE owner=?", owner).Scan(&secret)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if copy(key[:], secret) != len(key) {
			return corrupt("invalid archive key")
		}
		return nil
	})
	return key, err
}

// ErrConflict reports that an operation_id was already committed for a
// different request binding.
var ErrConflict = errors.New("operation identity conflict")

// ErrNothingToTransfer reports an export or restore on a database with no saved
// tables or checkpoint yet.
var ErrNothingToTransfer = shell.Classify(shell.UnknownObject, errors.New("nothing to transfer"))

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
	if len(req.Image) > shell.ImageBytes {
		return out, shell.ErrImageTooLarge
	}
	if req.Action == "import" && len(req.Image) == 0 {
		return out, shell.Classify(shell.Unsupported, errors.New("empty import file"))
	}
	if (req.Action == "import") != (len(req.Image) > 0) || (req.Action == "export") != (req.Table != "") {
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
			var release func()
			transfer, image, release, err = f.exportTableFromCopy(ctx, e, budget, in, req, meta.Generation, out.Roots)
			if err != nil {
				return ArchiveReview{}, err
			}
			defer func() {
				if out.release == nil {
					release()
				}
			}()
			retain = release
		} else {
			image = req.Image
			if secret, err = f.archiveKey(ctx, out.Roots, false); err != nil {
				return ArchiveReview{}, err
			}
			if transfer, _, err = shell.OpenTransfer(image, secret); err != nil {
				return ArchiveReview{}, err
			}
		}
		out.Tables = []string{transfer.Table}
		out.SourceGeneration = transfer.Generation
		out.Sources = transfer.Sources
		out.Roots = append(out.Roots, transfer.RootID)
		if err := review(transfer.Digest); err != nil {
			return ArchiveReview{}, err
		}
		if req.Mode == "apply" {
			if req.Action == "export" {
				out.Image = image
			} else {
				in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
					if w.RootID != e.Key || w.Generation != req.Generation || w.Destructive || len(w.Objects) != 1 {
						return ErrStale
					}
					return ctx.Err()
				}
				result, err = shell.Import(ctx, in, bytes.NewReader(image), secret, req.Generation)
			}
		}
	case "restore":
		if req.Generation == 0 {
			return ArchiveReview{}, ErrNothingToTransfer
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

func (f *Frame) exportTableFromCopy(ctx context.Context, e Entry, budget relation.Budget, in shell.Invocation, req ArchiveRequest, generation int64, roots []string) (shell.Transfer, []byte, func(), error) {
	if generation == 0 {
		return shell.Transfer{}, nil, nil, ErrNothingToTransfer
	}
	secret, err := f.archiveKey(ctx, roots, req.Mode == "apply")
	if err != nil {
		return shell.Transfer{}, nil, nil, err
	}
	if secret == [32]byte{} {
		// A review describes the table. Its file is never released.
		if _, err := rand.Read(secret[:]); err != nil {
			return shell.Transfer{}, nil, nil, err
		}
	}
	release, err := budget.Reserve(ctx, e.Key, shell.ImageBytes)
	if err != nil {
		return shell.Transfer{}, nil, nil, err
	}
	keep := false
	defer func() {
		if !keep {
			release()
		}
	}()
	buf := bytes.NewBuffer(make([]byte, 0, shell.ImageBytes))
	in.AdmitWrite = func(ctx context.Context, w shell.Write) error {
		if w.RootID != e.Key || w.Generation != req.Generation || !slices.Equal(w.Objects, []string{req.Table}) {
			return ErrStale
		}
		return ctx.Err()
	}
	exportIn, cleanupCopy, err := f.area.directory.exportInvocation(ctx, e.Key, in)
	if err != nil {
		return shell.Transfer{}, nil, nil, err
	}
	defer cleanupCopy()
	transfer, err := shell.Export(ctx, exportIn, req.Table, buf, secret)
	if err != nil {
		return shell.Transfer{}, nil, nil, err
	}
	keep = true
	return transfer, buf.Bytes(), release, nil
}
