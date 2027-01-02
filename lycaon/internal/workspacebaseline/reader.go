package workspacebaseline

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
	_ "modernc.org/sqlite"
)

// MaxContentBytes bounds the bodies a baseline pins for text merging. Overlay
// captures pin every changed body regardless of size.
const MaxContentBytes = 2 << 20

// File records metadata even when the body cannot participate in a text merge.
//
// A baseline manifest lists the prepared branch before the worker ran. An
// overlay manifest lists only the paths the worker changed; there Deleted marks
// a tombstone and every regular file carries its body.
type File struct {
	Size      int64
	MtimeNano int64
	SHA256    string
	// opaque marks entries whose bytes were not pinned in the blob store:
	// folders, symlinks, and baseline files over MaxContentBytes.
	opaque bool
	// Mode is the permission bits and file type as os.FileMode.
	Mode uint32
	// LinkTarget is the symlink destination when the entry is a symlink.
	LinkTarget string
	// Deleted marks a path the worker removed. Overlay manifests only.
	Deleted bool
}

// HasContent reports whether the manifest pinned this regular file's bytes in
// the blob store.
func (f File) HasContent() bool {
	return !f.Deleted && !f.opaque && f.SHA256 != "" && os.FileMode(f.Mode).IsRegular()
}

// HasDigest reports whether the manifest recorded this regular file's SHA-256
// digest, whether or not its bytes were pinned in the blob store.
func (f File) HasDigest() bool {
	return !f.Deleted && f.SHA256 != "" && os.FileMode(f.Mode).IsRegular()
}

// Entry is one manifest row with its structured identity. RootID and ScopeRel
// key the entry; Path is its captured display spelling.
type Entry struct {
	RootID   string
	ScopeRel string
	Path     string
	File     File
}

type Reader struct {
	db     *sql.DB
	blobs  *sourceblob.Store
	format int
}

func Open(ctx context.Context, path string, blobs *sourceblob.Store) (*Reader, error) {
	if path == "" || !filepath.IsAbs(path) || blobs == nil {
		return nil, fmt.Errorf("workspace baseline reference is missing or invalid")
	}
	u := url.URL{Scheme: "file", OmitHost: true, Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Set("mode", "ro")
	q.Set("immutable", "1")
	u.RawQuery = q.Encode()
	d, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	var format int
	err = d.QueryRowContext(ctx, "SELECT version FROM manifest").Scan(&format)
	if err != nil {
		_ = d.Close()
		return nil, fmt.Errorf("open workspace baseline: %w", err)
	}
	// Format 1 manifests key entries by display path; format 2 keys them by
	// (root_id, scope_rel). Both stay readable for in-flight references.
	if format != 1 && format != 2 {
		_ = d.Close()
		return nil, fmt.Errorf("unsupported workspace manifest format %d", format)
	}
	columns := legacyKeyColumns
	if format == 2 {
		columns = identityKeyColumns
	}
	err = d.QueryRowContext(ctx, "SELECT "+columns+","+fileColumns+" FROM files LIMIT 0").Scan()
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = d.Close()
		return nil, fmt.Errorf("invalid workspace manifest shape: %w", err)
	}
	if format == 2 {
		var invalid bool
		// The primary-key probe keeps opening independent of manifest size.
		err := d.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM files WHERE root_id = '')").Scan(&invalid)
		if err != nil {
			_ = d.Close()
			return nil, fmt.Errorf("validate workspace manifest identities: %w", err)
		}
		if invalid {
			_ = d.Close()
			return nil, fmt.Errorf("workspace manifest contains an entry without a root identity")
		}
	}
	return &Reader{db: d, blobs: blobs, format: format}, nil
}

func (r *Reader) Close() error { return r.db.Close() }

const fileColumns = "size, mtime_ns, sha256, opaque, mode, link_target, deleted"

const fileByDisplay = " FROM files WHERE path = ?"
const fileByIdentity = " FROM files WHERE root_id = ? AND scope_rel = ?"

const legacyKeyColumns = "path"
const identityKeyColumns = "root_id, scope_rel, path"

func scanFile(scan func(dest ...any) error, f *File) error {
	return scan(&f.Size, &f.MtimeNano, &f.SHA256, &f.opaque, &f.Mode, &f.LinkTarget, &f.Deleted)
}

func (r *Reader) Lookup(ctx context.Context, path string) (File, bool, error) {
	var f File
	row := r.db.QueryRowContext(ctx, "SELECT "+fileColumns+fileByDisplay, path)
	err := scanFile(row.Scan, &f)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, false, nil
	}
	return f, err == nil, err
}

// SourceVersionAnchor is the exact trunk ledger identity bound to one baseline
// file when the worker baseline manifest was captured.
type SourceVersionAnchor struct {
	FileID    string
	VersionID string
	SHA256    string
}

// LookupSourceVersion returns the exact ledger version identity frozen for
// (rootID, scopeRel) at baseline capture time. Manifests without a
// source_versions table or entries without a validated anchor return ok=false.
func (r *Reader) LookupSourceVersion(ctx context.Context, rootID, scopeRel string) (SourceVersionAnchor, bool, error) {
	if r == nil || r.db == nil || r.format != 2 {
		return SourceVersionAnchor{}, false, nil
	}
	if err := validateIdentity(rootID, scopeRel); err != nil {
		return SourceVersionAnchor{}, false, err
	}
	var hasTable int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type = 'table' AND name = 'source_versions'`).Scan(&hasTable); err != nil {
		return SourceVersionAnchor{}, false, err
	}
	if hasTable == 0 {
		return SourceVersionAnchor{}, false, nil
	}
	var anchor SourceVersionAnchor
	err := r.db.QueryRowContext(ctx, `
		SELECT file_id, version_id, sha256
		FROM source_versions
		WHERE root_id = ? AND scope_rel = ?
	`, rootID, scopeRel).Scan(&anchor.FileID, &anchor.VersionID, &anchor.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceVersionAnchor{}, false, nil
	}
	if err != nil {
		return SourceVersionAnchor{}, false, err
	}
	if anchor.FileID == "" || anchor.VersionID == "" || anchor.SHA256 == "" {
		return SourceVersionAnchor{}, false, nil
	}
	return anchor, true, nil
}

// LookupIdentity fetches one entry by its structured identity. Format 1
// manifests only recorded display spellings, so the identity is spelled back
// out the way capture wrote it.
func (r *Reader) LookupIdentity(ctx context.Context, roots []projectroot.RootRef, rootID, scopeRel string) (File, bool, error) {
	if r.format == 2 {
		if err := validateIdentity(rootID, scopeRel); err != nil {
			return File{}, false, err
		}
		var f File
		row := r.db.QueryRowContext(ctx, "SELECT "+fileColumns+fileByIdentity, rootID, scopeRel)
		err := scanFile(row.Scan, &f)
		if errors.Is(err, sql.ErrNoRows) {
			return File{}, false, nil
		}
		return f, err == nil, err
	}
	display, err := displayPathFor(roots, rootID, scopeRel)
	if err != nil {
		return File{}, false, err
	}
	return r.Lookup(ctx, display)
}

// The manifest pass has already compared every recorded file. The
// additions walk needs only presence, not another copy of every row.
func (r *Reader) visitAdditions(ctx context.Context, roots []projectroot.RootRef, branch string, visit func(Change) error) error {
	where := fileByIdentity
	if r.format == 1 {
		where = fileByDisplay
	}
	stmt, err := r.db.PrepareContext(ctx, "SELECT 1"+where)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	return Branch(roots, branch)(ctx, func(file CaptureFile) error {
		present, err := overlayContent(file.Info)
		if err != nil || !present {
			return err
		}
		var row *sql.Row
		if r.format == 1 {
			display, err := displayPathFor(roots, file.RootID, file.ScopeRel)
			if err != nil {
				return err
			}
			row = stmt.QueryRowContext(ctx, display)
		} else {
			if err := validateIdentity(file.RootID, file.ScopeRel); err != nil {
				return err
			}
			row = stmt.QueryRowContext(ctx, file.RootID, file.ScopeRel)
		}
		var found int
		if err := row.Scan(&found); !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return visit(Change{RootID: file.RootID, ScopeRel: file.ScopeRel, Path: file.Path, Kind: ChangeCreated, FileType: file.Info.Mode().Type()})
	})
}

// Each visits every manifest row in display-path order, tombstones included.
func (r *Reader) Each(ctx context.Context, visit func(string, File) error) error {
	rows, err := r.db.QueryContext(ctx, "SELECT path, "+fileColumns+" FROM files ORDER BY path")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path string
		var f File
		if err := rows.Scan(&path, &f.Size, &f.MtimeNano, &f.SHA256, &f.opaque, &f.Mode, &f.LinkTarget, &f.Deleted); err != nil {
			return err
		}
		if err := visit(path, f); err != nil {
			return err
		}
	}
	return rows.Err()
}

// EachIdentity visits every manifest row with its structured identity, in
// identity order for format 2 and display order for format 1.
func (r *Reader) EachIdentity(ctx context.Context, roots []projectroot.RootRef, visit func(Entry) error) error {
	if r.format == 2 {
		rows, err := r.db.QueryContext(ctx, "SELECT "+identityKeyColumns+","+fileColumns+" FROM files ORDER BY root_id, scope_rel")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var entry Entry
			if err := rows.Scan(&entry.RootID, &entry.ScopeRel, &entry.Path, &entry.File.Size, &entry.File.MtimeNano, &entry.File.SHA256, &entry.File.opaque, &entry.File.Mode, &entry.File.LinkTarget, &entry.File.Deleted); err != nil {
				return err
			}
			if err := validateIdentity(entry.RootID, entry.ScopeRel); err != nil {
				return err
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	return r.Each(ctx, func(path string, f File) error {
		rootID, scopeRel, err := parseDisplayPath(roots, path)
		if err != nil {
			return err
		}
		return visit(Entry{RootID: rootID, ScopeRel: scopeRel, Path: path, File: f})
	})
}

// Content distinguishes an absent file from an unreadable or opaque baseline.
func (r *Reader) Content(ctx context.Context, path string) (string, bool, error) {
	f, exists, err := r.Lookup(ctx, path)
	if err != nil || !exists || f.Deleted {
		return "", exists && !f.Deleted, err
	}
	text, err := r.text(ctx, path, f)
	return text, true, err
}

func (r *Reader) text(ctx context.Context, path string, f File) (string, error) {
	body, err := r.Body(ctx, path, f)
	if err != nil {
		return "", err
	}
	text, _, err := textfile.Decode(body, textfile.LimitsForRaw(MaxContentBytes))
	return text, err
}

// Body reads the recorded bytes of a file, text or not. An unpinned entry has none.
func (r *Reader) Body(ctx context.Context, path string, f File) ([]byte, error) {
	if !f.HasContent() {
		return nil, fmt.Errorf("workspace baseline holds no content of %s", path)
	}
	var body boundedBody
	if err := r.blobs.CopySHA(ctx, f.SHA256, &body); err != nil {
		return nil, fmt.Errorf("read workspace baseline %s: %w", path, err)
	}
	return body.Bytes(), nil
}

// parseDisplayPath reads Format-1 labels; bare paths belong to the primary root.
func parseDisplayPath(roots []projectroot.RootRef, path string) (rootID, scopeRel string, err error) {
	if len(roots) > 1 {
		primary, err := projectroot.PrimaryRoot(roots)
		if err != nil {
			return "", "", err
		}
		if strings.HasPrefix(path, "@") {
			label, rel, ok := strings.Cut(path[1:], "/")
			if !ok {
				return "", "", fmt.Errorf("invalid qualified baseline path")
			}
			for _, root := range roots {
				if strings.EqualFold(root.Label, label) {
					return root.ID, rel, nil
				}
			}
			return "", "", fmt.Errorf("unknown baseline root")
		}
		return primary.ID, path, nil
	}
	if len(roots) == 1 {
		return roots[0].ID, path, nil
	}
	return "", path, nil
}

// displayPathFor spells an identity the way format 1 capture wrote it.
func displayPathFor(roots []projectroot.RootRef, rootID, scopeRel string) (string, error) {
	if len(roots) <= 1 {
		return scopeRel, nil
	}
	primary, err := projectroot.PrimaryRoot(roots)
	if err != nil {
		return "", err
	}
	if rootID == primary.ID {
		return scopeRel, nil
	}
	for _, root := range roots {
		if root.ID == rootID {
			if root.Label == "" {
				return scopeRel, nil
			}
			return "@" + root.Label + "/" + scopeRel, nil
		}
	}
	return "", fmt.Errorf("unknown baseline root")
}

type boundedBody struct{ bytes.Buffer }

func (b *boundedBody) Write(p []byte) (int, error) {
	if b.Len()+len(p) > MaxContentBytes {
		return 0, fmt.Errorf("workspace baseline content exceeds limit")
	}
	return b.Buffer.Write(p)
}

// lookupPath resolves current display labels before reading a structured manifest.
func (r *Reader) lookupPath(ctx context.Context, roots []projectroot.RootRef, path string) (File, bool, error) {
	if r.format == 1 {
		return r.Lookup(ctx, path)
	}
	root, rel, err := manifestRoot(roots, path)
	if err != nil {
		return File{}, false, err
	}
	return r.LookupIdentity(ctx, roots, root.ID, rel)
}
