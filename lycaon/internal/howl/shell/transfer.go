package shell

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

// ErrTableExists reports an import whose table name already exists in the destination.
var ErrTableExists = errors.New("transfer destination occupied")

// Transfer describes an exported table. Digest identifies its image.
type Transfer struct {
	Sources       []Source
	RootID, Table string
	Generation    int64
	Digest        string `json:"-"`
}

// An exported file is an ordinary SQLite image of one table. After it, where
// SQLite does not look, comes its Transfer, encrypted under the exporting
// chat's key and bound to the image, and then the length of that. So nothing
// about the file is kept in the chat, and the file tells others nothing about
// the chat. A change to this format needs a new name here and a reader for the
// old one once it was released.
const (
	transferFormat = "howl table transfer v1\x00"
	// maxTransfer bounds the description of one exported table.
	maxTransfer = 32 << 10
)

func transferCipher(key [32]byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (t *Transfer) identify(image []byte) (bound []byte) {
	digest := sha256.Sum256(image)
	t.Digest = hex.EncodeToString(digest[:])
	return append([]byte(transferFormat), digest[:]...)
}

// sealTransfer appends the description to its image.
func sealTransfer(t *Transfer, image []byte, key [32]byte) ([]byte, error) {
	bound := t.identify(image)
	description, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	seal, err := transferCipher(key)
	if err != nil {
		return nil, err
	}
	sealed := seal.Seal(nil, nil, description, bound)
	if len(description) > maxTransfer || len(image)+len(sealed)+4 > ImageBytes {
		return nil, ErrImageTooLarge
	}
	// #nosec G115 -- len(sealed) is bounded below ImageBytes by the check above.
	return binary.BigEndian.AppendUint32(append(image, sealed...), uint32(len(sealed))), nil
}

// OpenTransfer authenticates an exported file before it exposes the
// description or the image.
func OpenTransfer(file []byte, key [32]byte) (Transfer, []byte, error) {
	var t Transfer
	refused := fail(Unsupported, "unverified transfer")
	if key == [32]byte{} || len(file) < 4 || len(file) > ImageBytes {
		return t, nil, refused
	}
	end := len(file) - 4
	start := int64(end) - int64(binary.BigEndian.Uint32(file[end:]))
	if start <= 0 {
		return t, nil, refused
	}
	seal, err := transferCipher(key)
	if err != nil {
		return t, nil, err
	}
	image := file[:start]
	description, err := seal.Open(nil, nil, file[start:end], t.identify(image))
	if err != nil || json.Unmarshal(description, &t) != nil {
		return Transfer{}, nil, refused
	}
	return t, image, nil
}

// Export is callable by the host's reviewed file owner only. The writer is
// a staged destination. Its owner rechecks authority at final publication.
func Export(ctx context.Context, in Invocation, table string, output io.Writer, key [32]byte) (Transfer, error) {
	var t Transfer
	if key == [32]byte{} || output == nil {
		return t, errors.New("missing export authority")
	}
	_, err := runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := sqlconn.Change(ctx, s.store.c, "BEGIN"); err != nil {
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
		b, name, deps, err := s.store.snapshotTable(ctx, table)
		if err != nil {
			return err
		}
		if err := sqlconn.Change(ctx, s.store.c, "COMMIT"); err != nil {
			return err
		}
		sources, rootID, gen := deps.ordered(), s.store.leases["main"].RootID, s.store.generations["main"]
		t = Transfer{Sources: sources, RootID: rootID, Table: name, Generation: gen}
		if b, err = sealTransfer(&t, b, key); err != nil {
			return err
		}
		if err := s.approve(ctx, Write{Sources: sources, SQL: "EXPORT " + quote(table) + " " + t.Digest, RootID: rootID, Generation: gen, Objects: []string{table}}); err != nil {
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
func Import(ctx context.Context, in Invocation, input io.Reader, key [32]byte, expectedGeneration int64) (Result, error) {
	if key == [32]byte{} || input == nil {
		return Result{Status: 1}, errors.New("missing import authority")
	}
	return runTransfer(ctx, in, func(ctx context.Context, s *session) error {
		if err := s.checkDelivery(ctx); err != nil {
			return err
		}
		if s.store.generations["main"] != expectedGeneration {
			return fail(Stale, "stale import generation")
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
		t, b, err := OpenTransfer(b[:n], key)
		if err != nil {
			return err
		}
		if s.store.policy.Reserved(t.Table) {
			return fail(Admission, "reserved destination")
		}
		if err := checkNewName(t.Table); err != nil {
			return err
		}
		p := &admit.Plan{SQL: "IMPORT " + quote(t.Table) + " " + t.Digest, Writes: map[admit.Object]bool{{DB: "main", Name: admit.Fold(t.Table)}: true}}
		releaseImage, err := in.Budget.Reserve(ctx, s.store.leases["main"].RootID, int64(2*len(b)))
		if err != nil {
			return err
		}
		defer releaseImage()
		return s.transact(ctx, func(own bool) error {
			return s.store.withImage(ctx, b, func(ctx context.Context, c *sql.Conn) error {
				deps := proof{}
				deps.add(Source{Root: t.RootID, Relation: "workspace"})
				for _, src := range t.Sources {
					deps.add(src)
				}
				if err := s.store.authorize(ctx, deps); err != nil {
					return err
				}
				var collision bool
				if err := s.store.c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE name=? COLLATE NOCASE)", t.Table).Scan(&collision); err != nil {
					return err
				}
				if collision {
					return classify(Admission, ErrTableExists)
				}
				if err := s.admitWrite(ctx, p, deps, own); err != nil {
					return err
				}
				return s.restoreTable(ctx, c, t.Table, deps)
			})
		})
	})
}

func (s *session) restoreTable(ctx context.Context, c *sql.Conn, name string, deps proof) error {
	p, err := copyTable(ctx, c, s.store.c, name, s.store.policy)
	if err != nil {
		return err
	}
	return s.recordTransfer(ctx, p, deps)
}
func (s *session) recordTransfer(ctx context.Context, p *admit.Plan, deps proof) error {
	s.store.tx.mark(deps)
	s.result.recordSources(deps)
	return s.store.record(ctx, p, deps)
}

func runTransfer(ctx context.Context, in Invocation, fn func(context.Context, *session) error) (result Result, err error) {
	defer func() {
		if err != nil {
			err = stopped(ctx, err)
			result.Status = 1
		} else if result.Partial() {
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
		return result, fail(ReadOnly, "read-only database")
	}
	err = fn(ctx, s)
	return s.result, err
}
