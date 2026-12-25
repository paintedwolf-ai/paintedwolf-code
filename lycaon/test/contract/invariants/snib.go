// Package invariants binds the shared snib invariant core to the
// paintedwolf-code repository layout and product-specific corpus parts.
package invariants

import (
	"bytes"
	"sync"

	"github.com/paintedwolf-ai/snib"
)

// Layout describes the paintedwolf-code repository layout.
var Layout = snib.Layout{
	ModuleSubdir:        "lycaon",
	GoRoots:             []string{"internal", "cmd", "pkg", "config", "test"},
	SourceRoots:         []string{"internal", "cmd", "pkg"},
	FixturePlaceholders: []string{"cmd", "pkg", "config", "test"},
}

// Source names the module's product source directories.
var Source = []string{"internal", "cmd", "pkg"}

// Type aliases re-exported from github.com/paintedwolf-ai/snib.
type (
	Family           = snib.Family
	Invariant        = snib.Invariant
	Anchor           = snib.Anchor
	Exemption        = snib.Exemption
	Result           = snib.Result
	Finding          = snib.Finding
	Run              = snib.Run
	Corpus           = snib.Corpus
	Stats            = snib.Stats
	GoCorpus         = snib.GoCorpus
	GoFile           = snib.GoFile
	Declaration      = snib.Declaration
	Program          = snib.Program
	TypedPackage     = snib.TypedPackage
	Entry            = snib.Entry
	GitEntry         = snib.GitEntry
	TreeFile         = snib.TreeFile
	Resolution       = snib.Resolution
	ResolutionKind   = snib.ResolutionKind
	NotRefKind       = snib.NotRefKind
	UnresolvedReason = snib.UnresolvedReason
	ObjectKind       = snib.ObjectKind
	Identity         = snib.Identity
	FileCoverage     = snib.FileCoverage
	RefUse           = snib.RefUse
	Reference        = snib.Reference
)

// RefUse values re-exported from snib.
const (
	RefCall  = snib.RefCall
	RefValue = snib.RefValue
)

// ObjectKind values re-exported from snib.
const (
	ObjType = snib.ObjType
)

// Core evaluation, anchor, and AST helpers re-exported from snib.
var (
	Evaluate     = snib.Evaluate
	AnchorFunc   = snib.AnchorFunc
	File         = snib.File
	Dir          = snib.Dir
	GoPath       = snib.GoPath
	Package      = snib.Package
	Decl         = snib.Decl
	Func         = snib.Func
	Named        = snib.Named
	Production   = snib.Production
	Tests        = snib.Tests
	AnyGo        = snib.AnyGo
	Under        = snib.Under
	FuncName     = snib.FuncName
	StringLit    = snib.StringLit
	StringLits   = snib.StringLits
	SelectorName = snib.SelectorName
	CalleeName   = snib.CalleeName
	CallExprs    = snib.CallExprs
	ReceiverType = snib.ReceiverType
	TypeName     = snib.TypeName
	IdentityOf   = snib.IdentityOf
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

// FilePackageRefs visits references in f to package-level declarations in pkg,
// skipping f without parsing its AST when f neither belongs to nor imports pkg.
func FilePackageRefs(r *Run, f *GoFile, pkg string, visit func(Reference)) {
	if pkg == "" {
		r.Fatalf("FilePackageRefs: empty package path")
	}
	if f == nil || (!f.Imports(pkg) && f.Pkg != pkg) {
		return
	}
	r.PackageRefs(f, f.Syntax(), pkg, visit)
}

// FileRefsTo visits references in f to any of targets. Files that cannot
// reference any target (by package import for package-level targets, or by
// identifier presence in source bytes) are skipped without parsing their AST,
// while still delegating target validation to r.RefsTo.
func FileRefsTo(r *Run, f *GoFile, visit func(Reference), targets ...Identity) {
	if f == nil || !fileMayReferenceTargets(f, targets) {
		r.RefsTo(f, nil, visit, targets...)
		return
	}
	r.RefsTo(f, f.Syntax(), visit, targets...)
}

func fileMayReferenceTargets(f *GoFile, targets []Identity) bool {
	if len(targets) == 0 {
		return false
	}
	pkgMatch := false
	for _, t := range targets {
		if t.Name == "" {
			return false
		}
		if t.Recv != "" || t.Pkg == "" {
			pkgMatch = true
			continue
		}
		if f.Pkg == t.Pkg || f.Imports(t.Pkg) {
			pkgMatch = true
		}
	}
	if !pkgMatch {
		return false
	}
	src := f.Bytes()
	for _, t := range targets {
		if bytes.Contains(src, []byte(t.Name)) {
			return true
		}
	}
	return false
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

// Shared returns the process-wide corpus of the enclosing repository.
func Shared() (*Corpus, error) {
	shared.once.Do(func() {
		var root string
		root, shared.err = snib.FindRoot("lycaon/go.mod")
		if shared.err == nil {
			shared.corpus = Load(root)
		}
	})
	return shared.corpus, shared.err
}
