package forbiddencalls

import (
	"go/ast"
	"go/types"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	storePath         = internalPath + "session/store"
	workerResultsPath = internalPath + "session/workerresults"
)

// updatesMessages matches a whole statement that changes, replaces or deletes a
// stored message, including quoted SQLite identifiers. SQL built in Go is not read.
var (
	updatesMessages = regexp.MustCompile(`(?is)\b(?:UPDATE(?:\s+OR\s+\w+)?|REPLACE\s+INTO|INSERT\s+OR\s+REPLACE\s+INTO|DELETE\s+FROM)\s+(?:"messages"|` + "`messages`" + `|\[messages\]|messages\b)|` +
		`\bINSERT\s+(?:OR\s+\w+\s+)?INTO\s+(?:"messages"|` + "`messages`" + `|\[messages\]|messages\b)[^;]*\bDO\s+UPDATE\b`)
	sqlComments = regexp.MustCompile(`--[^\n]*|(?s)/\*.*?\*/`)
)

// messageUpdateQueries returns the generated methods whose SQL changes a
// row of the messages table.
func messageUpdateQueries(r *invariants.Run) map[invariants.Identity]bool {
	out := map[invariants.Identity]bool{}
	for _, path := range r.Glob("lycaon/internal/db/queries/*.sql") {
		for _, query := range strings.Split(r.Text(path), "-- name: ")[1:] {
			head, body, _ := strings.Cut(query, "\n")
			name, _, _ := strings.Cut(head, " ")
			if updatesMessages.MatchString(sqlComments.ReplaceAllString(body, " ")) {
				out[invariants.Identity{Pkg: internalPath + "db", Recv: "Queries", Name: name}] = true
			}
		}
	}
	r.Expect(len(out), "queries that update messages")
	return out
}

// transcriptUpdates finds every method that reaches an update query in the
// store and in the packages that implement the worker results' writer.
// Interface methods count when such a method implements them.
type transcriptUpdates struct {
	queries map[invariants.Identity]bool
	methods map[*types.Func]bool
}

func loadTranscriptUpdates(r *invariants.Run, pkgs []*invariants.TypedPackage) *transcriptUpdates {
	u := &transcriptUpdates{queries: messageUpdateQueries(r), methods: map[*types.Func]bool{}}
	uses := map[*types.Func][]*types.Func{}
	for _, pkg := range pkgs {
		if pkg.Path != storePath && !implementsWriter(pkg, transcriptWriter(r, pkgs)) {
			continue
		}
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				from, _ := pkg.Info.Defs[fn.Name].(*types.Func)
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if id, ok := n.(*ast.Ident); ok {
						if to, ok := pkg.Info.Uses[id].(*types.Func); ok {
							uses[from] = append(uses[from], to.Origin())
						}
					}
					return true
				})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for from, targets := range uses {
			for _, to := range targets {
				if !u.methods[from] && u.updates(to) {
					u.methods[from], changed = true, true
				}
			}
		}
	}
	return u
}

func (u *transcriptUpdates) updates(fn *types.Func) bool {
	if id, _, ok := invariants.IdentityOf(fn); ok && u.queries[id] || u.methods[fn] {
		return true
	}
	port, ok := receiver(fn).(*types.Interface)
	if !ok {
		return false
	}
	for method := range u.methods {
		if recv := method.Signature().Recv(); recv != nil && method.Name() == fn.Name() && types.Implements(recv.Type(), port) {
			return true
		}
	}
	return false
}

func receiver(fn *types.Func) types.Type {
	if recv := fn.Signature().Recv(); recv != nil {
		return recv.Type().Underlying()
	}
	return nil
}

func transcriptWriter(r *invariants.Run, pkgs []*invariants.TypedPackage) *types.Interface {
	for _, pkg := range pkgs {
		if pkg.Path == workerResultsPath {
			if obj := pkg.Types.Scope().Lookup("TranscriptWriter"); obj != nil {
				if port, ok := obj.Type().Underlying().(*types.Interface); ok {
					return port
				}
			}
		}
	}
	r.Fatalf("workerresults.TranscriptWriter is not an interface")
	return nil
}

func implementsWriter(pkg *invariants.TypedPackage, writer *types.Interface) bool {
	scope := pkg.Types.Scope()
	for _, name := range scope.Names() {
		obj, ok := scope.Lookup(name).(*types.TypeName)
		if ok && !types.IsInterface(obj.Type()) && types.Implements(types.NewPointer(obj.Type()), writer) {
			return true
		}
	}
	return false
}

// reportCardUpdates reports each update that the worker results call or
// declare in one of their interfaces.
func reportCardUpdates(r *invariants.Run, pkg *invariants.TypedPackage, updates *transcriptUpdates) {
	for i, file := range pkg.Syntax() {
		f := pkg.Files[i]
		ast.Inspect(file, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			if fn, ok := pkg.Info.Defs[id].(*types.Func); ok {
				if _, port := receiver(fn).(*types.Interface); port && updates.updates(fn) {
					r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(id.Pos()) + ":" + fn.Name()}, "declares %s, which updates stored messages; append worker cards", fn.Name())
				}
			}
			if fn, ok := pkg.Info.Uses[id].(*types.Func); ok && fn.Pkg() != pkg.Types && updates.updates(fn.Origin()) {
				r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(id.Pos()) + ":" + fn.Name()}, "calls %s, which updates stored messages; append worker cards", fn.Name())
			}
			return true
		})
	}
}

// The rule reads types and calls inside the store. It does not see a change
// function that puts a copy read earlier over the row it is given.
var storedMessageChanges = []invariants.Invariant{{
	Name:  "stored-messages-change-on-the-row-of-their-transaction",
	Claim: "A stored message is changed on the row that its own write transaction reads, so what another writer stored, the reference of a withheld secret included, stays.",
	Anchors: []invariants.Anchor{
		invariants.Package("internal/session/store"),
		invariants.Decl("pkg/api", "Message"),
	},
	Check: checkStoredMessageChanges,
}}

func checkStoredMessageChanges(r *invariants.Run) {
	pkgs := r.TypedPackages(invariants.Source...)
	updates := loadTranscriptUpdates(r, pkgs)
	seen := 0
	for _, pkg := range pkgs {
		if pkg.Path != storePath {
			continue
		}
		for i, file := range pkg.Syntax() {
			f := pkg.Files[i]
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				obj, _ := pkg.Info.Defs[fn.Name].(*types.Func)
				if !updates.methods[obj] {
					continue
				}
				seen++
				if obj.Exported() && carriesMessage(obj.Signature().Params()) {
					r.ReportAt(fn.Name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Body.Pos())}, "%s takes a whole message and updates the stored one; take a MessageChange", obj.Name())
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					id, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					if read, ok := pkg.Info.Uses[id].(*types.Func); ok && readsOutsideTransaction(read, pkg.Types) && !updates.updates(read.Origin()) {
						r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(id.Pos())}, "%s reads the message outside the transaction that changes it", read.Name())
					}
					return true
				})
			}
		}
	}
	r.Expect(seen, "store functions that update messages")
}

// readsOutsideTransaction reports a reader of the store that returns messages
// and takes neither a transaction nor its queries.
func readsOutsideTransaction(fn *types.Func, store *types.Package) bool {
	if fn.Pkg() != store || !fn.Exported() || !carriesMessage(fn.Signature().Results()) {
		return false
	}
	for v := range fn.Signature().Params().Variables() {
		if ptr, ok := v.Type().(*types.Pointer); ok {
			switch ptr.Elem().String() {
			case "database/sql.Tx", internalPath + "db.Queries":
				return false
			}
		}
	}
	return true
}

func carriesMessage(tuple *types.Tuple) bool {
	for v := range tuple.Variables() {
		t := v.Type()
		if slice, ok := t.(*types.Slice); ok {
			t = slice.Elem()
		}
		if isAPIMessageType(t) {
			return true
		}
	}
	return false
}
