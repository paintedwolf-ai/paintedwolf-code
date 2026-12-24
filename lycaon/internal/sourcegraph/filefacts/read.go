package filefacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// Queryer is a database or a transaction.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func each(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, scan func(*sql.Rows) error, query string, args ...any) (err error) {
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
	fileColumns = "id, path, lang, size, problem, nodes, sites, python, flags, header, lost, gaps, open"
	declSelect  = `SELECT d.file, d.slot, d.idx, d.parent, d.start, d.stop, d.line, d.col, t.name, d.scope, n.name, q.name, k.name, d.flags, d.shape FROM fact_decls d
 JOIN fact_names t ON t.id=d.node JOIN fact_names n ON n.id=d.name JOIN fact_names q ON q.id=d.qualified JOIN fact_names k ON k.id=d.kind`
	siteSelect = `SELECT s.file, s.ord, s.idx, s.parent, s.start, s.stop, s.line, s.col, t.name, s.owner, w.name, s.word_line, l.name, u.name, s.target, s.flags,
 r.name, s.options, x.name, m.name, s.own, n.name, p.name, s.arguments FROM fact_sites s
 JOIN fact_names t ON t.id=s.node JOIN fact_names w ON w.id=s.word JOIN fact_names l ON l.id=s.spelling JOIN fact_names u ON u.id=s.use
 JOIN fact_names r ON r.id=s.reason JOIN fact_names x ON x.id=s.runs JOIN fact_names m ON m.id=s.module JOIN fact_names n ON n.id=s.name JOIN fact_names p ON p.id=s.package`
	importSelect = `SELECT i.file, i.idx, i.parent, i.start, i.stop, i.line, i.col, t.name, m.name, i.anchor, i.own, n.name, a.name, i.flags, p.name FROM fact_imports i
 JOIN fact_names t ON t.id=i.node JOIN fact_names m ON m.id=i.module JOIN fact_names n ON n.id=i.name JOIN fact_names a ON a.id=i.alias JOIN fact_names p ON p.id=i.problem`
)

func scanFile(row interface{ Scan(...any) error }) (Head, error) {
	var f Head
	var flags int
	if err := row.Scan(&f.ID, &f.Path, &f.Lang, &f.Size, &f.Problem, &f.Nodes, &f.Calls, &f.Python, &flags, &f.Header, packed{&f.Lost}, packed{&f.Gaps}, packed{&f.Open}); err != nil {
		return f, err
	}
	f.DirectImports = flags&fileDirectImports != 0
	f.Broken, f.HasText, f.DirectProof, f.LostImports = flags&fileBroken != 0, flags&fileText != 0, flags&fileDirect != 0, flags&fileLostImports != 0
	return f, nil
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
		&s.Reason, packed{&s.Options}, &ref.Runs, &ref.Module.Name, &ref.Module.Own, &ref.Name, &ref.Package, packed{&ref.Arguments})
	if flags&siteUnknownUse == 0 {
		returned := flags&siteReturned != 0
		s.Returned = &returned
	}
	if flags&siteRefers != 0 {
		ref.setFlags(flags)
		s.Reference = &ref
	}
	return file, s, err
}

func (r *Reference) setFlags(flags int) {
	r.Kind, r.Module.From, r.Relative = uint8(flags&(siteAnchor-1)), uint8(flags>>siteKindBits&7), flags&siteRelative != 0
}

func scanImport(rows *sql.Rows) (file int64, m Import, err error) {
	var flags int
	err = rows.Scan(&file, &m.Index, &m.Parent, &m.Start, &m.End, &m.Line, &m.Column, &m.Kind, &m.Module.Name, &m.Module.From, &m.Module.Own, &m.Name, &m.Alias, &flags, &m.Problem)
	m.Invalid, m.Local = flags&importInvalid != 0, flags&importLocal != 0
	return file, m, err
}

// Load returns everything stored for a path, or nil.
func Load(ctx context.Context, q Queryer, path string) (*File, error) {
	head, err := scanFile(q.QueryRowContext(ctx, "SELECT "+fileColumns+" FROM fact_files WHERE path=?", path))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id, f := head.ID, &head.File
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

// Reader looks up stored facts within one transaction, so that all answers to
// a question come from one state of the tables.
type Reader struct {
	ctx   context.Context
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
	heads []Head
}

func NewReader(ctx context.Context, tx *sql.Tx) *Reader {
	return &Reader{ctx: ctx, tx: tx, stmts: map[string]*sql.Stmt{}}
}

// Close releases the statements. The transaction stays open.
func (r *Reader) Close() error {
	var errs []error
	for _, s := range r.stmts {
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}

func (r *Reader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	s := r.stmts[query]
	if s == nil {
		var err error
		if s, err = r.tx.PrepareContext(ctx, query); err != nil {
			return nil, err
		}
		r.stmts[query] = s
	}
	return s.QueryContext(ctx, args...)
}

func (r *Reader) each(scan func(*sql.Rows) error, query string, args ...any) error {
	return each(r.ctx, r, scan, query, args...)
}

// Head is a stored file without its rows. Calls is how many calls it has.
type Head struct {
	ID    int64
	Calls int
	File
}

// Heads lists every stored file. The list belongs to the reader.
func (r *Reader) Heads() ([]Head, error) {
	if r.heads != nil {
		return r.heads, nil
	}
	heads := []Head{}
	err := r.each(func(rows *sql.Rows) error {
		f, err := scanFile(rows)
		heads = append(heads, f)
		return err
	}, "SELECT "+fileColumns+" FROM fact_files")
	if err != nil {
		return nil, err
	}
	r.heads = heads
	return heads, nil
}

// Placed is a declaration with the file and position it is stored at. Package
// is set for a Go function.
type Placed struct {
	File    int64
	Slot    int
	Package string
	Decl
}

func (r *Reader) placed(query string, args ...any) (out []Placed, err error) {
	err = r.each(func(rows *sql.Rows) error {
		file, slot, d, err := scanDecl(rows)
		out = append(out, Placed{File: file, Slot: slot, Decl: d})
		return err
	}, query, args...)
	return out, err
}

const nameID = "(SELECT id FROM fact_names WHERE name=?)"

// Decls are the declarations of one file.
func (r *Reader) Decls(file int64) ([]Placed, error) {
	return r.placed(declSelect+" WHERE d.file=? ORDER BY d.slot", file)
}

// Module is the declaration that stands for a file as a whole.
func (r *Reader) Module(file int64) ([]Placed, error) {
	return r.placed(declSelect+" WHERE d.file=? AND d.slot=0", file)
}

// Qualified are the declarations that their file calls name in full.
func (r *Reader) Qualified(name string) ([]Placed, error) {
	return r.placed(declSelect+" WHERE d.qualified="+nameID+" AND d.idx<>0 ORDER BY d.file, d.slot", name)
}

// Members are the declarations called name directly in a scope of a file.
func (r *Reader) Members(file int64, scope int, name string) ([]Placed, error) {
	return r.placed(declSelect+" WHERE d.name="+nameID+" AND d.file=? AND d.scope=? AND d.idx<>0 ORDER BY d.slot", name, file, scope)
}

// InPackage are the declarations that others find under a package.
func (r *Reader) InPackage(name string) ([]Placed, error) {
	return r.placed(declSelect+" JOIN fact_packages z ON z.file=d.file AND z.slot=d.slot WHERE z.name="+nameID+" ORDER BY d.file, z.ord", name)
}

// GoFunctions are the functions called name in any Go package.
func (r *Reader) GoFunctions(name string) (out []Placed, err error) {
	out, err = r.placed(declSelect+" JOIN fact_go_functions g ON g.file=d.file AND g.slot=d.slot WHERE g.name="+nameID+" ORDER BY d.file, g.ord", name)
	if err != nil {
		return nil, err
	}
	i := 0
	return out, r.each(func(rows *sql.Rows) error {
		err := rows.Scan(&out[i].Package)
		i++
		return err
	}, "SELECT p.name FROM fact_go_functions g JOIN fact_names p ON p.id=g.package WHERE g.name="+nameID+" ORDER BY g.file, g.ord", name)
}

// Forward is what a scope of a file gives out under alias without declaring it.
func (r *Reader) Forward(file int64, scope int, alias string) (found *Forward, err error) {
	err = r.each(func(rows *sql.Rows) error {
		found = &Forward{Scope: scope, Alias: alias}
		return rows.Scan(&found.Module, &found.Name, &found.Invalid)
	}, `SELECT m.name, n.name, r.invalid FROM fact_forwards r JOIN fact_names m ON m.id=r.module JOIN fact_names n ON n.id=r.name
 WHERE r.file=? AND r.scope=? AND r.alias=`+nameID, file, scope, alias)
	return found, err
}

// Changed calls visit for every module whose members some file assigns.
func (r *Reader) Changed(visit func(file int64, m Module)) error {
	return r.each(func(rows *sql.Rows) error {
		var file int64
		var m Module
		err := rows.Scan(&file, &m.Name, &m.From, &m.Own)
		if err == nil {
			visit(file, m)
		}
		return err
	}, "SELECT c.file, n.name, c.anchor, c.own FROM fact_changed_modules c JOIN fact_names n ON n.id=c.module")
}

// Sites are the calls of one file.
func (r *Reader) Sites(file int64) ([]Site, error) {
	return r.sites(" WHERE s.file=? ORDER BY s.ord", file)
}

// SitesAt are the calls at these positions of a file.
func (r *Reader) SitesAt(file int64, at []int) ([]Site, error) {
	list, err := json.Marshal(at)
	if err != nil {
		return nil, err
	}
	return r.sites(" WHERE s.file=? AND s.ord IN (SELECT value FROM json_each(?)) ORDER BY s.ord", file, string(list))
}

func (r *Reader) sites(which string, args ...any) (out []Site, err error) {
	err = r.each(func(rows *sql.Rows) error {
		_, s, err := scanSite(rows)
		out = append(out, s)
		return err
	}, siteSelect+which, args...)
	return out, err
}

// Groups are what the calls of one file refer to in other files.
func (r *Reader) Groups(file int64) (out []Group, err error) {
	err = r.each(func(rows *sql.Rows) error {
		var g Group
		var flags int
		err := rows.Scan(&g.Count, &g.Word, &flags, &g.Runs, &g.Module.Name, &g.Module.Own, &g.Name, &g.Package, packed{&g.Arguments})
		g.setFlags(flags)
		out = append(out, g)
		return err
	}, `SELECT g.count, w.name, g.flags, x.name, m.name, g.own, n.name, p.name, g.arguments FROM fact_groups g JOIN fact_names w ON w.id=g.word
 JOIN fact_names x ON x.id=g.runs JOIN fact_names m ON m.id=g.module JOIN fact_names n ON n.id=g.name JOIN fact_names p ON p.id=g.package
 WHERE g.file=? ORDER BY g.ord`, file)
	return out, err
}

// Imports are the imports of one file in the order they are written.
func (r *Reader) Imports(file int64) (out []Import, err error) {
	err = r.each(func(rows *sql.Rows) error {
		_, m, err := scanImport(rows)
		out = append(out, m)
		return err
	}, importSelect+" WHERE i.file=? ORDER BY i.ord", file)
	return out, err
}

// Spellings are the names that a declaration called name can be called by:
// its own, and each one that a module gives it when it passes it on.
func (r *Reader) Spellings(name string) ([]string, error) {
	names, seen := []string{name}, map[string]bool{name: true}
	for i := 0; i < len(names); i++ {
		if err := r.each(func(rows *sql.Rows) error {
			var alias string
			err := rows.Scan(&alias)
			if err == nil && !seen[alias] {
				seen[alias] = true
				names = append(names, alias)
			}
			return err
		}, "SELECT a.name FROM fact_forwards r JOIN fact_names a ON a.id=r.alias WHERE r.name="+nameID, names[i]); err != nil {
			return nil, err
		}
	}
	return names, nil
}

// Mentions are the calls of each file, by position, that are written with one of
// the words, or refer to something under one.
func (r *Reader) Mentions(words map[string]bool) (map[int64][]int, error) {
	files := map[int64][]int{}
	for name := range words {
		for _, column := range []string{"want", "word"} {
			query := "SELECT file, ord FROM fact_sites WHERE " + column + "=" + nameID
			if column == "word" {
				query += " AND word<>want"
			}
			if err := r.each(func(rows *sql.Rows) error {
				var file int64
				var ord int
				err := rows.Scan(&file, &ord)
				files[file] = append(files[file], ord)
				return err
			}, query, name); err != nil {
				return nil, err
			}
		}
	}
	for file, sites := range files {
		slices.Sort(sites)
		files[file] = slices.Compact(sites)
	}
	return files, nil
}
