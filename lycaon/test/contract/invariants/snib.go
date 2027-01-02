// Package invariants binds the shared snib invariant core to the
// paintedwolf-code repository layout and product-specific corpus parts.
package invariants

import (
	"sync"

	"github.com/paintedwolf-ai/snib"
)

// Layout describes the paintedwolf-code repository layout.
var Layout = snib.Layout{
	ModuleSubdir:        "lycaon",
	GoRoots:             []string{"internal", "cmd", "pkg", "config", "test"},
	SourceRoots:         []string{"internal", "cmd", "pkg"},
	FixturePlaceholders: []string{"internal", "cmd", "pkg", "config", "test"},
}

// Source names the module's product source directories.
var Source = []string{"internal", "cmd", "pkg"}

// Type aliases re-exported from github.com/paintedwolf-ai/snib.
type (
	Family             = snib.Family
	Invariant          = snib.Invariant
	Anchor             = snib.Anchor
	ID                 = snib.ID
	Exemption          = snib.Exemption
	Result             = snib.Result
	Finding            = snib.Finding
	InputSite          = snib.InputSite
	SiteError          = snib.SiteError
	TargetFailure      = snib.TargetFailure
	FixtureImportError = snib.FixtureImportError
	Run                = snib.Run
	Corpus             = snib.Corpus
	Stats              = snib.Stats
	GoCorpus           = snib.GoCorpus
	GoFile             = snib.GoFile
	Declaration        = snib.Declaration
	Program            = snib.Program
	TypedPackage       = snib.TypedPackage
	BuildContext       = snib.BuildContext
	UnexaminedFile     = snib.UnexaminedFile
	Entry              = snib.Entry
	GitEntry           = snib.GitEntry
	TreeFile           = snib.TreeFile
	Resolution         = snib.Resolution
	UnresolvedReason   = snib.UnresolvedReason
	ObjectKind         = snib.ObjectKind
	Identity           = snib.Identity
	RefUse             = snib.RefUse
	Reference          = snib.Reference
	UsePolicy          = snib.UsePolicy
	StringStatus       = snib.StringStatus
	Projection         = snib.Projection
	Item               = snib.Item
	Side               = snib.Side
)

// RefUse values re-exported from snib.
const (
	RefCall  = snib.RefCall
	RefValue = snib.RefValue
)

// ObjectKind values re-exported from snib.
const (
	ObjType = snib.ObjType
	ObjFunc = snib.ObjFunc
)

// StringStatus and Projection values re-exported from snib.
const (
	StringConstant   = snib.StringConstant
	NotConstant      = snib.NotConstant
	StringUnresolved = snib.StringUnresolved
	Value            = snib.Value
	ByIdentity       = snib.ByIdentity
)

// Core evaluation, anchor, and AST helpers re-exported from snib.
var (
	Evaluate      = snib.Evaluate
	AnchorFunc    = snib.AnchorFunc
	File          = snib.File
	Dir           = snib.Dir
	GoPath        = snib.GoPath
	Package       = snib.Package
	Decl          = snib.Decl
	Func          = snib.Func
	Named         = snib.Named
	Production    = snib.Production
	Tests         = snib.Tests
	AnyGo         = snib.AnyGo
	Under         = snib.Under
	FuncName      = snib.FuncName
	LiteralString = snib.LiteralString
	StringLits    = snib.StringLits
	SelectorName  = snib.SelectorName
	CalleeName    = snib.CalleeName
	CallExprs     = snib.CallExprs
	ReceiverType  = snib.ReceiverType
	TypeName      = snib.TypeName
	IdentityOf    = snib.IdentityOf
	GoItem        = snib.GoItem
	InputItem     = snib.InputItem
	ReportUse     = snib.ReportUse
	AcceptUse     = snib.AcceptUse
)

// Part memoizes a derived input on c under name.
func Part[T any](c *Corpus, name string, load func() (T, error)) T {
	return snib.Part(c, name, load)
}

// RunPart memoizes a derived input under name like Part, replaying any
// unresolved references recorded during loading into every caller's Run.
func RunPart[T any](r *Run, name string, load func(*Run) (T, error)) T {
	return snib.RunPart(r, name, load)
}

var (
	familyScopeMu sync.Mutex
	activeScope   *familyScope
)

type familyScopeKey struct {
	corpus *Corpus
	name   string
}

type familyScope struct {
	mu    sync.Mutex
	parts map[familyScopeKey]any
}

// WithFamilyScope bounds FamilyPart and FamilyRunPart memoization to the
// lifetime of fn, releasing family-local indexes as soon as the family ends.
func WithFamilyScope(fn func()) {
	scope := &familyScope{parts: map[familyScopeKey]any{}}
	familyScopeMu.Lock()
	prev := activeScope
	activeScope = scope
	familyScopeMu.Unlock()
	defer func() {
		familyScopeMu.Lock()
		activeScope = prev
		familyScopeMu.Unlock()
		scope.mu.Lock()
		scope.parts = nil
		scope.mu.Unlock()
	}()
	fn()
}

// FamilyPart memoizes a family-local derived input for the active family scope,
// or falls back to Corpus-wide Part when no family scope is active.
func FamilyPart[T any](c *Corpus, name string, load func() (T, error)) T {
	familyScopeMu.Lock()
	scope := activeScope
	familyScopeMu.Unlock()
	if scope == nil {
		return snib.Part(c, name, load)
	}
	key := familyScopeKey{corpus: c, name: name}
	scope.mu.Lock()
	if v, ok := scope.parts[key]; ok {
		scope.mu.Unlock()
		return v.(T)
	}
	scope.mu.Unlock()

	val, err := load()
	if err != nil {
		// Delegate to snib.Part so error handling matches Part's contract.
		return snib.Part(c, name, func() (T, error) { return val, err })
	}
	scope.mu.Lock()
	if scope.parts != nil {
		if existing, ok := scope.parts[key]; ok {
			scope.mu.Unlock()
			return existing.(T)
		}
		scope.parts[key] = val
	}
	scope.mu.Unlock()
	return val
}

// FamilyRunPart memoizes a family-local Run-derived input for the active family
// scope, or falls back to Corpus-wide RunPart when no family scope is active.
func FamilyRunPart[T any](r *Run, name string, load func(*Run) (T, error)) T {
	familyScopeMu.Lock()
	scope := activeScope
	familyScopeMu.Unlock()
	if scope == nil {
		return snib.RunPart(r, name, load)
	}
	key := familyScopeKey{corpus: r.Corpus, name: "run:" + name}
	scope.mu.Lock()
	if v, ok := scope.parts[key]; ok {
		scope.mu.Unlock()
		return v.(T)
	}
	scope.mu.Unlock()

	val, err := load(r)
	if err != nil {
		return snib.RunPart(r, name, func(*Run) (T, error) { return val, err })
	}
	scope.mu.Lock()
	if scope.parts != nil {
		if existing, ok := scope.parts[key]; ok {
			scope.mu.Unlock()
			return existing.(T)
		}
		scope.parts[key] = val
	}
	scope.mu.Unlock()
	return val
}

// Load returns a corpus rooted at root with paintedwolf-code's layout.
func Load(root string) *Corpus {
	return snib.Load(root, Layout)
}

// LoadFixture returns a fixture corpus rooted at root with paintedwolf-code's layout.
func LoadFixture(root string) *Corpus {
	return snib.LoadFixture(root, Layout)
}

var shared struct {
	once   sync.Once
	corpus *Corpus
	err    error
}

// Open returns a new corpus of the enclosing repository. The caller closes it.
func Open() (*Corpus, error) {
	root, err := snib.FindRoot("lycaon/go.mod")
	if err != nil {
		return nil, err
	}
	return Load(root), nil
}

// Shared returns the process-wide corpus of the enclosing repository.
func Shared() (*Corpus, error) {
	shared.once.Do(func() { shared.corpus, shared.err = Open() })
	return shared.corpus, shared.err
}
