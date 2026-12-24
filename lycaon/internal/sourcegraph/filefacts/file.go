// Package filefacts keeps what each source file says by itself as rows of the
// declaration index. Nothing in it depends on another file: a call that other
// files decide is stored as the file writes it, and is bound when it is asked for.
package filefacts

import "strings"

// File is everything a file says about its declarations, calls and imports.
type File struct {
	Path, Lang string
	Size       int64
	// Problem says why nothing was read. The other fields are then empty.
	Problem     string
	Nodes       int
	Python      uint8
	Broken      bool
	HasText     bool
	DirectProof bool
	// DirectImports is set when every import of the file is known.
	DirectImports bool
	// Header is the package that the start of a broken or unread file declares.
	Header string
	// Lost holds the words of the text that a broken file's parser could not
	// read. LostImports is set when that text can bring in names it does not spell.
	Lost        []string
	LostImports bool
	Gaps        []Gap
	// Decls starts with the module that the file is.
	Decls []Decl
	Sites []Site
	// Open counts, by reason, the sites that the file itself leaves open.
	Open        map[string]int
	Imports     []Import
	Forwards    []Forward
	Packages    []Package
	GoFunctions []GoFunction
	// Changed are the modules whose members the file assigns.
	Changed []Module
}

// Gap is a region of a file that is written in a language nothing reads.
type Gap struct {
	Reason       string
	Line, Column int
}

// Node is a place in the file's syntax tree.
type Node struct {
	Index, Parent, Start, End, Line, Column int
	Kind                                    string
}

// Decl is a declaration. Qualified is its name within the file.
type Decl struct {
	Node
	Scope                    int
	Name, Qualified, Kind    string
	Exported, Static, Direct bool
	Shape                    Shape
}

// Shape is what is known of the parameters of a declaration, or of the
// arguments of a call.
type Shape struct {
	Count    int      `json:"n,omitempty"`
	Optional int      `json:"o,omitempty"`
	Labels   []string `json:"l,omitempty"`
	Literal  []string `json:"t,omitempty"`
	Exact    bool     `json:"e,omitempty"`
}

func (s Shape) empty() bool {
	return s.Count == 0 && s.Optional == 0 && len(s.Labels) == 0 && len(s.Literal) == 0 && !s.Exact
}

// Module is a module as a reference to it is written.
type Module struct {
	Name string
	From uint8
	Own  int
}

// Site is one call. Its own file decides it when Target or Reason is set, and
// other files do when Reference is.
type Site struct {
	Node
	// Owner is the position in Decls of the declaration the call is in.
	Owner int
	// Word is what Word gives for the callee, on line WordLine. A computed callee has none.
	Word     string
	WordLine int
	// Spelling is the callee as far as it can be written as a name.
	Spelling string
	// Returned is unset when the use of the result is not known.
	Returned *bool
	Use      string
	// Target is a position in Decls, or negative.
	Target    int
	Reference *Reference
	Reason    string
	// Options are the positions in Decls of the declarations it can mean.
	Options []int
}

// Reference is a callee that other files decide.
type Reference struct {
	Kind                uint8
	Runs, Name, Package string
	Module              Module
	Relative            bool
	Arguments           Shape
}

// Group is every site of a file that is written with one word and refers to the
// same thing elsewhere.
type Group struct {
	Word string
	Reference
	Count int
}

// wanted is the name that the declaration a call runs is found by.
func (s Site) wanted(decls []Decl) string {
	if s.Target >= 0 && s.Target < len(decls) {
		return Word(decls[s.Target].Name)
	}
	if s.Reference != nil {
		return s.Reference.Wanted(s.Word)
	}
	return s.Word
}

// Wanted is the word of what a call written with word refers to.
func (r Reference) Wanted(word string) string {
	if r.Name != "" {
		return Word(r.Name)
	}
	return word
}

// Import is a name that a file takes from a module. Name is empty for the
// module itself. Problem is set instead for a form that nothing reads, and
// for the second import under an alias, which has a row of its own as well.
type Import struct {
	Node
	Module      Module
	Name, Alias string
	Invalid     bool
	Problem     string
	// Local is set when the file itself contains the module.
	Local bool
}

// Forward is a name that a module gives out under Alias without declaring it.
type Forward struct {
	Scope               int
	Alias, Module, Name string
	Invalid             bool
}

// Package is a name under which others find the declaration at position Decl.
type Package struct {
	Name string
	Decl int
}

// GoFunction is a function that the files of one Go package share.
type GoFunction struct {
	Name, Package string
	Decl          int
}

// Word is the part of a name that every way to write it has in common. It is
// without what qualifies the name, and in lower case, because some languages
// call a function in any case.
func Word(name string) string {
	if at := strings.LastIndexAny(name, `.:/\`); at+1 < len(name) {
		name = name[at+1:]
	}
	return strings.ToLower(name)
}
