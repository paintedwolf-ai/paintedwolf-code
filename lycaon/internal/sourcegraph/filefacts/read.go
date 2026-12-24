package filefacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// Queryer is a database or a transaction.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func each(ctx context.Context, q Queryer, scan func(*sql.Rows) error, query string, args ...any) (err error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// packed reads a JSON column that is NULL when it holds nothing.
type packed struct{ into any }

func (p packed) Scan(v any) error {
	switch v := v.(type) {
	case nil:
		return nil
	case string:
		return json.Unmarshal([]byte(v), p.into)
	case []byte:
		return json.Unmarshal(v, p.into)
	}
	return errors.New("column holds no text")
}

const (
	fileColumns = "id, path, lang, size, problem, nodes, python, flags, lost, gaps"
	declSelect  = `SELECT d.file, d.slot, d.idx, d.parent, d.start, d.stop, d.line, d.col, t.name, d.scope, n.name, q.name, k.name, d.flags, d.shape FROM fact_decls d
 JOIN fact_names t ON t.id=d.node JOIN fact_names n ON n.id=d.name JOIN fact_names q ON q.id=d.qualified JOIN fact_names k ON k.id=d.kind`
	siteSelect = `SELECT s.file, s.ord, s.idx, s.parent, s.start, s.stop, s.line, s.col, t.name, s.owner, w.name, s.word_line, l.name, u.name, s.target, s.flags,
 r.name, s.options, b.name, x.name, m.name, s.own, n.name, p.name, s.arguments FROM fact_sites s
 JOIN fact_names t ON t.id=s.node JOIN fact_names w ON w.id=s.word JOIN fact_names l ON l.id=s.spelling JOIN fact_names u ON u.id=s.use
 JOIN fact_names r ON r.id=s.reason JOIN fact_names b ON b.id=s.basis JOIN fact_names x ON x.id=s.runs JOIN fact_names m ON m.id=s.module JOIN fact_names n ON n.id=s.name JOIN fact_names p ON p.id=s.package`
	importSelect = `SELECT i.file, i.idx, i.parent, i.start, i.stop, i.line, i.col, t.name, m.name, i.anchor, i.own, n.name, a.name, i.invalid FROM fact_imports i
 JOIN fact_names t ON t.id=i.node JOIN fact_names m ON m.id=i.module JOIN fact_names n ON n.id=i.name JOIN fact_names a ON a.id=i.alias`
)

func scanFile(row interface{ Scan(...any) error }) (int64, *File, error) {
	f := &File{}
	var id int64
	var flags int
	if err := row.Scan(&id, &f.Path, &f.Lang, &f.Size, &f.Problem, &f.Nodes, &f.Python, &flags, packed{&f.Lost}, packed{&f.Gaps}); err != nil {
		return 0, nil, err
	}
	f.Broken, f.HasText, f.DirectProof, f.LostImports = flags&fileBroken != 0, flags&fileText != 0, flags&fileDirect != 0, flags&fileLostImports != 0
	return id, f, nil
}

func scanDecl(rows *sql.Rows) (file int64, slot int, d Decl, err error) {
	var flags int
	err = rows.Scan(&file, &slot, &d.Index, &d.Parent, &d.Start, &d.End, &d.Line, &d.Column, &d.Node.Kind, &d.Scope, &d.Name, &d.Qualified, &d.Kind, &flags, packed{&d.Shape})
	d.Exported, d.Static, d.Direct = flags&declExported != 0, flags&declStatic != 0, flags&declDirect != 0
	return file, slot, d, err
}

func scanSite(rows *sql.Rows) (file int64, s Site, err error) {
	var ref Reference
	var ord, flags int
	err = rows.Scan(&file, &ord, &s.Index, &s.Parent, &s.Start, &s.End, &s.Line, &s.Column, &s.Kind, &s.Owner, &s.Word, &s.WordLine, &s.Spelling, &s.Use, &s.Target, &flags,
		&s.Reason, packed{&s.Options}, &s.Basis, &ref.Runs, &ref.Module.Name, &ref.Module.Own, &ref.Name, &ref.Package, packed{&ref.Arguments})
	if flags&siteUnknownUse == 0 {
		returned := flags&siteReturned != 0
		s.Returned = &returned
	}
	s.Bounded = flags&siteBounded != 0
	if flags&siteRefers != 0 {
		ref.Kind, ref.Module.From, ref.Relative = uint8(flags&(siteAnchor-1)), uint8(flags>>siteKindBits&7), flags&siteRelative != 0
		s.Reference = &ref
	}
	return file, s, err
}

func scanImport(rows *sql.Rows) (file int64, m Import, err error) {
	err = rows.Scan(&file, &m.Index, &m.Parent, &m.Start, &m.End, &m.Line, &m.Column, &m.Kind, &m.Module.Name, &m.Module.From, &m.Module.Own, &m.Name, &m.Alias, &m.Invalid)
	return file, m, err
}

// Load returns everything stored for a path, or nil.
func Load(ctx context.Context, q Queryer, path string) (*File, error) {
	id, f, err := scanFile(q.QueryRowContext(ctx, "SELECT "+fileColumns+" FROM fact_files WHERE path=?", path))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return f, errors.Join(
		each(ctx, q, func(rows *sql.Rows) error {
			_, _, d, err := scanDecl(rows)
			f.Decls = append(f.Decls, d)
			return err
		}, declSelect+" WHERE d.file=? ORDER BY d.slot", id),
		each(ctx, q, func(rows *sql.Rows) error {
			_, s, err := scanSite(rows)
			f.Sites = append(f.Sites, s)
			return err
		}, siteSelect+" WHERE s.file=? ORDER BY s.ord", id),
		each(ctx, q, func(rows *sql.Rows) error {
			_, m, err := scanImport(rows)
			f.Imports = append(f.Imports, m)
			return err
		}, importSelect+" WHERE i.file=? ORDER BY i.ord", id),
		each(ctx, q, func(rows *sql.Rows) error {
			var r Forward
			err := rows.Scan(&r.Scope, &r.Alias, &r.Module, &r.Name, &r.Invalid)
			f.Forwards = append(f.Forwards, r)
			return err
		}, `SELECT r.scope, a.name, m.name, n.name, r.invalid FROM fact_forwards r
 JOIN fact_names a ON a.id=r.alias JOIN fact_names m ON m.id=r.module JOIN fact_names n ON n.id=r.name WHERE r.file=? ORDER BY r.ord`, id),
		each(ctx, q, func(rows *sql.Rows) error {
			var p Package
			err := rows.Scan(&p.Name, &p.Decl)
			f.Packages = append(f.Packages, p)
			return err
		}, "SELECT n.name, p.slot FROM fact_packages p JOIN fact_names n ON n.id=p.name WHERE p.file=? ORDER BY p.ord", id),
		each(ctx, q, func(rows *sql.Rows) error {
			var g GoFunction
			err := rows.Scan(&g.Name, &g.Package, &g.Decl)
			f.GoFunctions = append(f.GoFunctions, g)
			return err
		}, "SELECT n.name, p.name, g.slot FROM fact_go_functions g JOIN fact_names n ON n.id=g.name JOIN fact_names p ON p.id=g.package WHERE g.file=? ORDER BY g.ord", id),
		each(ctx, q, func(rows *sql.Rows) error {
			var m Module
			err := rows.Scan(&m.Name, &m.From, &m.Own)
			f.Changed = append(f.Changed, m)
			return err
		}, "SELECT n.name, c.anchor, c.own FROM fact_changed_modules c JOIN fact_names n ON n.id=c.module WHERE c.file=? ORDER BY c.ord", id),
	)
}
