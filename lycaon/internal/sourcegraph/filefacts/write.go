package filefacts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// maxNames bounds the names a Writer remembers between files.
const maxNames = 1 << 16

// Writer puts files into the tables within one transaction.
type Writer struct {
	ctx   context.Context
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
	names map[string]int64
	err   error
}

func NewWriter(ctx context.Context, tx *sql.Tx) *Writer {
	return &Writer{ctx: ctx, tx: tx, stmts: map[string]*sql.Stmt{}, names: map[string]int64{}}
}

// Close releases the statements. The transaction stays open.
func (w *Writer) Close() error {
	var errs []error
	for _, s := range w.stmts {
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}

func (w *Writer) stmt(query string) *sql.Stmt {
	s := w.stmts[query]
	if s == nil && w.err == nil {
		if s, w.err = w.tx.PrepareContext(w.ctx, query); w.err == nil {
			w.stmts[query] = s
		}
	}
	return s
}

func (w *Writer) exec(query string, args ...any) {
	if s := w.stmt(query); w.err == nil {
		_, w.err = s.ExecContext(w.ctx, args...)
	}
}

func (w *Writer) number(query string, args ...any) int64 {
	var n int64
	if s := w.stmt(query); w.err == nil {
		w.err = s.QueryRowContext(w.ctx, args...).Scan(&n)
	}
	return n
}

func (w *Writer) name(s string) int64 {
	if id, ok := w.names[s]; ok {
		return id
	}
	// The update that changes nothing lets the row's number be returned.
	id := w.number("INSERT INTO fact_names(name) VALUES(?) ON CONFLICT(name) DO UPDATE SET name=name RETURNING id", s)
	if len(w.names) >= maxNames {
		clear(w.names)
	}
	w.names[s] = id
	return id
}

func (w *Writer) text(v any, empty bool) any {
	if empty {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil && w.err == nil {
		w.err = err
	}
	return string(raw)
}

func bit(on bool, value int) int {
	if on {
		return value
	}
	return 0
}

// Put replaces everything stored for the file's path.
func (w *Writer) Put(f *File) error {
	flags := bit(f.Broken, fileBroken) | bit(f.HasText, fileText) | bit(f.DirectProof, fileDirect) | bit(f.LostImports, fileLostImports) | bit(f.DirectImports, fileDirectImports)
	id := w.number("INSERT OR REPLACE INTO fact_files VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id",
		w.clear(f.Path), f.Path, f.Lang, f.Size, f.Problem, f.Nodes, len(f.Sites), f.Python, flags, f.Header, w.text(f.Lost, !f.Broken), w.text(f.Gaps, len(f.Gaps) == 0), w.text(f.Open, len(f.Open) == 0))
	for slot, d := range f.Decls {
		flags := bit(d.Exported, declExported) | bit(d.Static, declStatic) | bit(d.Direct, declDirect)
		w.exec("INSERT INTO fact_decls VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", id, slot, d.Index, d.Parent, d.Start, d.End, d.Line, d.Column, w.name(d.Node.Kind),
			d.Scope, w.name(d.Name), w.name(d.Qualified), w.name(d.Kind), flags, w.text(d.Shape, d.Shape.empty()))
	}
	for ord, s := range f.Sites {
		w.site(id, ord, s, f.Decls)
	}
	w.groups(id, f.Sites)
	for ord, m := range f.Imports {
		w.exec("INSERT INTO fact_imports VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", id, ord, m.Index, m.Parent, m.Start, m.End, m.Line, m.Column, w.name(m.Kind),
			w.name(m.Module.Name), m.Module.From, m.Module.Own, w.name(m.Name), w.name(m.Alias), bit(m.Invalid, importInvalid)|bit(m.Local, importLocal), w.name(m.Problem))
	}
	for ord, r := range f.Forwards {
		w.exec("INSERT INTO fact_forwards VALUES(?,?,?,?,?,?,?)", id, ord, r.Scope, w.name(r.Alias), w.name(r.Module), w.name(r.Name), r.Invalid)
	}
	for ord, p := range f.Packages {
		w.exec("INSERT INTO fact_packages VALUES(?,?,?,?)", id, ord, w.name(p.Name), p.Decl)
	}
	for ord, g := range f.GoFunctions {
		w.exec("INSERT INTO fact_go_functions VALUES(?,?,?,?,?)", id, ord, w.name(g.Name), w.name(g.Package), g.Decl)
	}
	for ord, m := range f.Changed {
		w.exec("INSERT INTO fact_changed_modules VALUES(?,?,?,?,?)", id, ord, w.name(m.Name), m.From, m.Own)
	}
	return w.err
}

func (w *Writer) site(file int64, ord int, s Site, decls []Decl) {
	ref := Reference{}
	if s.Reference != nil {
		ref = *s.Reference
	}
	flags := ref.flags() | bit(s.Reference != nil, siteRefers) |
		bit(s.Returned == nil, siteUnknownUse) | bit(s.Returned != nil && *s.Returned, siteReturned)
	w.exec("INSERT INTO fact_sites VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", file, ord, s.Index, s.Parent, s.Start, s.End, s.Line, s.Column, w.name(s.Kind),
		s.Owner, w.name(s.Word), s.WordLine, w.name(s.wanted(decls)), w.name(s.Spelling), w.name(s.Use), s.Target, flags, w.name(s.Reason),
		w.text(s.Options, len(s.Options) == 0), w.name(ref.Runs), w.name(ref.Module.Name), ref.Module.Own, w.name(ref.Name), w.name(ref.Package),
		w.text(ref.Arguments, ref.Arguments.empty()))
}

func (r Reference) flags() int {
	return int(r.Kind) | int(r.Module.From)*siteAnchor | bit(r.Relative, siteRelative)
}

func (w *Writer) groups(file int64, sites []Site) {
	var groups []Group
	at := map[string]int{}
	for _, s := range sites {
		if s.Reference == nil {
			continue
		}
		key := fmt.Sprintf("%q %#v", s.Word, *s.Reference)
		if i, ok := at[key]; ok {
			groups[i].Count++
			continue
		}
		at[key] = len(groups)
		groups = append(groups, Group{Word: s.Word, Reference: *s.Reference, Count: 1})
	}
	for ord, g := range groups {
		w.exec("INSERT INTO fact_groups VALUES(?,?,?,?,?,?,?,?,?,?,?)", file, ord, g.Count, w.name(g.Word), g.flags(), w.name(g.Runs),
			w.name(g.Module.Name), g.Module.Own, w.name(g.Name), w.name(g.Package), w.text(g.Arguments, g.Arguments.empty()))
	}
}

// clear drops the rows of a path's file and returns its number, which is new
// when nothing was stored.
func (w *Writer) clear(path string) any {
	s := w.stmt("SELECT id FROM fact_files WHERE path=?")
	if w.err != nil {
		return nil
	}
	var id int64
	switch err := s.QueryRowContext(w.ctx, path).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		// SQLite gives a new row the next number for a null one.
		return nil
	case err != nil:
		w.err = err
		return nil
	}
	for _, table := range parts {
		w.exec("DELETE FROM "+table+" WHERE file=?", id)
	}
	return id
}

// Remove drops everything stored for a path.
func (w *Writer) Remove(path string) error {
	if id := w.clear(path); id != nil {
		w.exec("DELETE FROM fact_files WHERE id=?", id)
	}
	return w.err
}

// Reset gives the tables their current form, without rows.
func Reset(ctx context.Context, tx *sql.Tx) error {
	for _, table := range append([]string{"fact_names", "fact_files"}, parts...) {
		if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, Schema)
	return err
}
