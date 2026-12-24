package graph

import (
	"context"
	"path"
	"strings"
)

// summaryFileChargeBytes is the up-front per-file charge for inventory listing,
// source, and export-index bookkeeping beyond s.list()'s per-file listing charge.
// Measured over 880 files across all 44 grammar samples (20 copies each):
// live HeapAlloc delta = 2,262.0 B/file; subtracting s.list() (~607 B/file) and
// per-entry export charges (~655.3 B/file) leaves ~999.7 B/file of source and
// export-index bookkeeping, rounded up to 1,088 B/file (17 * 64).
const summaryFileChargeBytes int64 = 1088

const (
	exportEntryBaseBytes int64 = 192
	exportAliasBaseBytes int64 = 64
)

// exportFile holds the copied cross-file exports of one summarized file so the
// invocation pins no whole fileSummary after pass 1.
type exportFile struct {
	file      File
	recovered bool
	// rebinds is set when unread text of the file can bring in any name.
	rebinds     bool
	hasText     bool
	directProof bool
	root        Node
	nodes       int
	py          pythonModule
	hasRoot     bool
	rootDecl    summaryDecl
	decls       []summaryDecl
	reexports   []reexportEntry
	stars       []string
}

type pass1DefCapture struct {
	file        File
	nodes       int
	recovered   bool
	gaps        []SyntaxGap
	hasText     bool
	directProof bool
	root        Node
	rows        [][]any
	chargeStart int
	chargeEnd   int
	dropped     bool
}

type pass1DefCollector struct {
	chargeDst *[]func()
	byFile    []pass1DefCapture
	byPath    map[string]int
}

func newPass1DefCollector() *pass1DefCollector {
	return &pass1DefCollector{byPath: map[string]int{}}
}

func cloneSummaryDecl(d summaryDecl) summaryDecl {
	d.name = strings.Clone(d.name)
	d.qualified = strings.Clone(d.qualified)
	d.kind = strings.Clone(d.kind)
	d.node.Kind = strings.Clone(d.node.Kind)
	d.node.Field = strings.Clone(d.node.Field)
	if len(d.params.labels) > 0 {
		labels := make([]string, len(d.params.labels))
		for i, l := range d.params.labels {
			labels[i] = strings.Clone(l)
		}
		d.params.labels = labels
	}
	if len(d.params.literal) > 0 {
		lit := make([]string, len(d.params.literal))
		for i, l := range d.params.literal {
			lit[i] = strings.Clone(l)
		}
		d.params.literal = lit
	}
	return d
}

func cloneReexportEntry(r reexportEntry) reexportEntry {
	r.alias = strings.Clone(r.alias)
	r.module = strings.Clone(r.module)
	r.name = strings.Clone(r.name)
	return r
}

func declStringBytes(d summaryDecl) int64 {
	n := int64(len(d.name) + len(d.qualified) + len(d.kind) + len(d.node.Kind) + len(d.node.Field))
	for _, l := range d.params.labels {
		n += int64(len(l))
	}
	for _, t := range d.params.literal {
		n += int64(len(t))
	}
	return n
}

func exportDeclBytes(d summaryDecl) int64 {
	return exportEntryBaseBytes + declStringBytes(d)
}

func exportPackageBytes(p packageExport, d summaryDecl) int64 {
	return exportEntryBaseBytes + int64(len(p.name)) + declStringBytes(d)
}

func exportGoFuncBytes(g goFuncExport, d summaryDecl) int64 {
	return exportEntryBaseBytes + int64(len(g.dir)+len(g.pkg)+len(g.name)) + declStringBytes(d)
}

func exportReexportBytes(r reexportEntry) int64 {
	return exportEntryBaseBytes + int64(len(r.alias)+len(r.module)+len(r.name))
}

type exportCopyTx struct {
	v            *summaryView
	file         File
	chargeDst    *[]func()
	defs         *pass1DefCollector
	chargeMark   int
	prevVisited  int
	filesMark    int
	addedModules []namespace
	addedPkgs    []namespace
	addedGoFuncs []goFunction
	addedGoFile  bool
	addedWrites  []string
	leftOutUndo  leftOutUndo
	defMark      int
	defAdded     bool
}

func (tx *exportCopyTx) rollback() {
	rollbackSlice(tx.chargeDst, tx.chargeMark)
	tx.v.visited = tx.prevVisited
	if len(tx.v.files) > tx.filesMark {
		clear(tx.v.files[tx.filesMark:])
		tx.v.files = tx.v.files[:tx.filesMark]
	}
	delete(tx.v.byPath, tx.file.Path)
	for i := len(tx.addedModules) - 1; i >= 0; i-- {
		k := tx.addedModules[i]
		sl := tx.v.modules[k]
		sl[len(sl)-1] = nil
		sl = sl[:len(sl)-1]
		if len(sl) == 0 {
			delete(tx.v.modules, k)
		} else {
			tx.v.modules[k] = sl
		}
	}
	for i := len(tx.addedPkgs) - 1; i >= 0; i-- {
		k := tx.addedPkgs[i]
		sl := tx.v.pkgEntries[k]
		sl = sl[:len(sl)-1]
		if len(sl) == 0 {
			delete(tx.v.pkgEntries, k)
		} else {
			tx.v.pkgEntries[k] = sl
		}
	}
	for i := len(tx.addedGoFuncs) - 1; i >= 0; i-- {
		k := tx.addedGoFuncs[i]
		sl := tx.v.goFuncs[k]
		sl = sl[:len(sl)-1]
		if len(sl) == 0 {
			delete(tx.v.goFuncs, k)
		} else {
			tx.v.goFuncs[k] = sl
		}
	}
	if tx.addedGoFile {
		dir := path.Dir(tx.file.Path)
		if sl := tx.v.goFiles[dir]; len(sl) == 1 {
			delete(tx.v.goFiles, dir)
		} else {
			tx.v.goFiles[dir] = sl[:len(sl)-1]
		}
	}
	for _, mod := range tx.addedWrites {
		delete(tx.v.writes, mod)
	}
	tx.v.leftOut.rollback(tx.leftOutUndo)
	if tx.defs != nil && tx.defAdded {
		delete(tx.defs.byPath, tx.file.Path)
		clear(tx.defs.byFile[tx.defMark:])
		tx.defs.byFile = tx.defs.byFile[:tx.defMark]
	}
}

func (tx *exportCopyTx) copyDecls(ctx context.Context, m *fileSummary, ef *exportFile) error {
	f := m.exports.file
	// Besides what is exported, keep what a re-export competes with or names.
	var reexportKeys map[symbol]bool
	if len(m.exports.reexports) > 0 {
		reexportKeys = make(map[symbol]bool, 2*len(m.exports.reexports))
		for _, r := range m.exports.reexports {
			reexportKeys[symbol{r.scope, r.alias}] = true
			if r.module == "" {
				reexportKeys[symbol{r.scope, r.name}] = true
			}
		}
	}
	for _, d := range m.exports.decls {
		// A private Rust function can be called from the modules below it.
		within := f.Lang == "rust" && d.kind == "function"
		if d.index == 0 || (!d.exported && !within && !reexportKeys[symbol{d.scope, d.name}]) {
			continue
		}
		copied := cloneSummaryDecl(d)
		if err := tx.v.charge(ctx, tx.chargeDst, exportDeclBytes(copied)); err != nil {
			return err
		}
		ef.decls = append(ef.decls, copied)
	}
	if len(m.exports.packages) > 0 {
		slotByIdx := make(map[int]int, len(m.exports.decls))
		for slot, d := range m.exports.decls {
			slotByIdx[d.index] = slot
		}
		for _, p := range m.exports.packages {
			slot, ok := slotByIdx[p.index]
			if !ok {
				continue
			}
			copied := cloneSummaryDecl(m.exports.decls[slot])
			if err := tx.v.charge(ctx, tx.chargeDst, exportPackageBytes(p, copied)); err != nil {
				return err
			}
			k := namespace{f.Lang, strings.Clone(p.name)}
			tx.v.pkgEntries[k] = append(tx.v.pkgEntries[k], pkgDeclEntry{file: f, decl: copied})
			tx.addedPkgs = append(tx.addedPkgs, k)
		}
	}
	if pkg := m.exports.goPackage; pkg != "" {
		if err := tx.v.charge(ctx, tx.chargeDst, exportAliasBaseBytes+int64(len(pkg))); err != nil {
			return err
		}
		dir := path.Dir(f.Path)
		tx.v.goFiles[dir] = append(tx.v.goFiles[dir], goFile{f.Path, strings.Clone(pkg), tx.v.declFrom(f, m.exports.decls[0]).id})
		tx.addedGoFile = true
	}
	for _, g := range m.exports.goFunctions {
		if g.slot < 0 || g.slot >= len(m.exports.decls) {
			continue
		}
		copied := cloneSummaryDecl(m.exports.decls[g.slot])
		if err := tx.v.charge(ctx, tx.chargeDst, exportGoFuncBytes(g, copied)); err != nil {
			return err
		}
		k := goFunction{strings.Clone(g.dir), strings.Clone(g.pkg), strings.Clone(g.name)}
		tx.v.goFuncs[k] = append(tx.v.goFuncs[k], pkgDeclEntry{file: f, decl: copied})
		tx.addedGoFuncs = append(tx.addedGoFuncs, k)
	}
	for _, r := range m.exports.reexports {
		copied := cloneReexportEntry(r)
		if err := tx.v.charge(ctx, tx.chargeDst, exportReexportBytes(copied)); err != nil {
			return err
		}
		ef.reexports = append(ef.reexports, copied)
	}
	for _, module := range m.exports.stars {
		if err := tx.v.charge(ctx, tx.chargeDst, exportAliasBaseBytes+int64(len(module))); err != nil {
			return err
		}
		ef.stars = append(ef.stars, strings.Clone(module))
	}
	return nil
}

// copyFileExports atomically copies one file's exports into the invocation's
// export index (and optionally emits definition rows in pass 1). On any error,
// every index entry, alias, written-module mark, uncertainty mark, definition
// row, and charge contributed by this file is rolled back.
func (v *summaryView) copyFileExports(ctx context.Context, s *Source, m *fileSummary, chargeDst *[]func(), defs *pass1DefCollector) error {
	f := m.exports.file
	tx := exportCopyTx{
		v:           v,
		file:        f,
		chargeDst:   chargeDst,
		defs:        defs,
		chargeMark:  len(*chargeDst),
		prevVisited: v.visited,
		filesMark:   len(v.files),
	}
	if defs != nil {
		tx.defMark = len(defs.byFile)
	}

	ef := &exportFile{
		file:        f,
		recovered:   m.exports.recovered,
		hasText:     m.exports.hasText,
		directProof: m.exports.directProof,
		root:        m.exports.root,
		nodes:       m.sites.nodes,
		py:          m.exports.py,
	}
	if len(m.exports.decls) > 0 {
		ef.hasRoot = true
		ef.rootDecl = cloneSummaryDecl(m.exports.decls[0])
	}

	for _, name := range m.exports.modules {
		if err := v.charge(ctx, chargeDst, exportAliasBaseBytes+int64(len(name))); err != nil {
			tx.rollback()
			return err
		}
		k := moduleKey(f.Lang, strings.Clone(name))
		v.modules[k] = append(v.modules[k], ef)
		tx.addedModules = append(tx.addedModules, k)
	}

	for _, mod := range m.exports.modified {
		if v.writes != nil && v.writes[mod] {
			continue
		}
		if err := v.charge(ctx, chargeDst, exportAliasBaseBytes+int64(len(mod))); err != nil {
			tx.rollback()
			return err
		}
		if v.writes == nil {
			v.writes = pythonMutations{}
		}
		cloned := strings.Clone(mod)
		v.writes[cloned] = true
		tx.addedWrites = append(tx.addedWrites, cloned)
	}

	if err := tx.copyDecls(ctx, m, ef); err != nil {
		tx.rollback()
		return err
	}

	if m.exports.recovered {
		if err := v.charge(ctx, chargeDst, m.exports.loss.bytes()); err != nil {
			tx.rollback()
			return err
		}
		ef.rebinds = m.exports.loss.rebinds()
		undo, err := v.leftOut.addTracked(ctx, s, v.layout, omission{file: f, reason: "parse_recovery", loss: m.exports.loss})
		if err != nil {
			tx.rollback()
			return err
		}
		tx.leftOutUndo = undo
	}

	if defs != nil {
		if err := defs.captureFile(ctx, v, m); err != nil {
			tx.rollback()
			return err
		}
		tx.defAdded = true
	}

	v.visited += m.sites.sites + len(m.exports.decls)
	v.files = append(v.files, ef)
	v.byPath[f.Path] = ef
	return nil
}

func (c *pass1DefCollector) captureFile(ctx context.Context, v *summaryView, m *fileSummary) error {
	f := m.exports.file
	defChargeStart := len(*c.chargeDst)
	if err := v.charge(ctx, c.chargeDst, int64(512*len(m.exports.decls))); err != nil {
		return err
	}
	defChargeEnd := len(*c.chargeDst)
	prefix := filePrefix(v.root, f)
	captured := make([][]any, 0, len(m.exports.decls))
	for _, b := range m.exports.decls {
		captured = append(captured, []any{
			nodeID(prefix, b.index, b.node),
			b.name,
			b.qualified,
			b.kind,
			f.Path,
			int64(b.node.Line),
			int64(b.node.Column),
			f.Lang,
		})
	}
	c.byPath[f.Path] = len(c.byFile)
	c.byFile = append(c.byFile, pass1DefCapture{
		file:        f,
		nodes:       m.sites.nodes,
		recovered:   m.exports.recovered,
		gaps:        m.exports.gaps,
		hasText:     m.exports.hasText,
		directProof: m.exports.directProof,
		root:        m.exports.root,
		rows:        captured,
		chargeStart: defChargeStart,
		chargeEnd:   defChargeEnd,
	})
	return nil
}

// dropFile removes one file's pass-1 captured definitions from a combined
// calls+definitions result and releases its definition-row charge.
func (c *pass1DefCollector) dropFile(path string) {
	if c == nil {
		return
	}
	idx, ok := c.byPath[path]
	if !ok {
		return
	}
	cap := &c.byFile[idx]
	if cap.dropped {
		return
	}
	cap.dropped = true
	clear(cap.rows)
	cap.rows = nil
	releases := *c.chargeDst
	for i := cap.chargeStart; i < cap.chargeEnd && i < len(releases); i++ {
		if releases[i] != nil {
			releases[i]()
			releases[i] = func() {}
		}
	}
}

// flush emits all non-dropped captured definitions into a in path order.
func (c *pass1DefCollector) flush(v *summaryView, a *analysis) {
	if c == nil {
		return
	}
	for _, cap := range c.byFile {
		if cap.dropped {
			continue
		}
		a.counts[scope{cap.file.Path, "definitions"}] = tally{count: int64(cap.nodes)}
		a.rows["definitions"] = append(a.rows["definitions"], cap.rows...)
		if cap.recovered {
			a.gap(cap.file, "definitions", "parse_recovery", "parse", nil, nil, nil)
			continue
		}
		a.unread(cap.file, cap.gaps)
		if cap.hasText {
			prefix := filePrefix(v.root, cap.file)
			a.recordScopeFor(cap.file, "definitions", cap.root, nodeID(prefix, 0, cap.root), cap.directProof)
		}
	}
}
