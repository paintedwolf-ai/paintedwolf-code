package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
)

func TestAuthorityBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("loopback-from-a-name-has-one-authority", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"loopback-from-a-name-has-one-authority", "internal/client/policy.go",
			"package client\nfunc local(host string) bool { return host == \"$\" }\n",
			"localhost", "example.org", 2, map[string]string{
				"lycaon/internal/egress/loopback.go": "package egress\nfunc SyntacticLoopback() {}\nfunc LoopbackLiteral() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("path-identity-has-one-authority", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"path-identity-has-one-authority", "internal/client/policy.go",
			"package client\nimport \"path/filepath\"\nfunc resolve(p string) { for p != \"\" { _, _ = filepath.$(p); p = filepath.Dir(p) } }\n",
			"EvalSymlinks", "Abs", 3, map[string]string{
				"lycaon/internal/fspath/path.go": "package fspath\nfunc CanonicalPath() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("confinement-producers-are-inventoried", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"confinement-producers-are-inventoried", "internal/client/policy.go",
			"package client\nimport \"github.com/lycaon/lycaon/internal/confine\"\nfunc construct() { _ = confine.${} }\n",
			"Confinement", "Options", 3, map[string]string{
				"lycaon/internal/confine/default.go":       "package confine\ntype Confinement struct{}\ntype Options struct{}\nfunc DefaultConfinement() {}\n",
				"lycaon/internal/tools/roots.go":           "package tools\nfunc ConfineRootsForAction() {}\n",
				"lycaon/internal/mcp/stdio.go":             "package mcp\nfunc stdioConfinement() {}\n",
				"lycaon/internal/tools/safecmd/confine.go": "package safecmd\nfunc Confine() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
	t.Run("toolchain-facts-come-from-the-catalog", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"toolchain-facts-come-from-the-catalog", "internal/confine/cache.go",
			"package confine\nfunc cache() string { return \"$\" }\n",
			"BUN_INSTALL_CACHE_DIR", "WORK_DIR", 2, map[string]string{
				"lycaon/internal/toolchain/catalog.go": "package toolchain\nfunc All() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
}

const engineFixture = "package main\nimport _ \"github.com/lycaon/lycaon/internal/client\"\nfunc main() {}\n"

const confineRootsFixture = `package confine
type Confinement struct{ Roots, GrantedWriteRoots []string }
type Request struct{ Roots, GrantedWriteRoots, ReadRoots []string }
func DefaultConfinement(req Request) Confinement { return Confinement{Roots: req.Roots} }
`

// Every way in which a path from source can become a write root, beside one
// that takes it from its caller.
func TestWriteRootsAreNotFixedInSource(t *testing.T) {
	t.Parallel()
	const imports = "package client\nimport (\"fmt\"; \"maps\"; \"path/filepath\"; \"slices\"; \"sync\"; \"github.com/lycaon/lycaon/internal/confine\"; \"github.com/lycaon/lycaon/internal/launch\")\n" +
		"var _ = fmt.Sprint; var _ = maps.Copy[map[string]int, map[string]int]; var _ sync.Map; var _ = filepath.Join; var _ = slices.Sort[[]string]; var _ launch.Files; var _ confine.Request\nconst fixed = \"/tmp\"\n"
	const launch = `package launch
import "github.com/lycaon/lycaon/internal/confine"
type Files struct{ Written []string }
type Context struct{ Files Files }
func (c Context) Run() { confine.DefaultConfinement(confine.Request{GrantedWriteRoots: c.Files.Written}) }
func Bind(c Context, written ...string) { c.Files.Written = append(c.Files.Written, written...); c.Run() }
func Confine(roots []string) { for _, root := range roots { add(root) } }
func add(root string) { _ = confine.Confinement{Roots: []string{root}} }
func Rooted(find func(string) string) { add(find("")) }
type Launcher interface{ Launch(root string) }
type worker struct{}
func (worker) Launch(root string) { add(root) }
func New() Launcher { return worker{} }
type Finder interface{ Find() string }
func Same(text string) string { return text }
func Fill(into *[]string, root string) { *into = append(*into, root) }
func From(f Finder) { add(f.Find()) }
type Grant struct{ Path string }
func Run(g Grant, more ...string) { Confine(append(more, g.Path)) }
func NewGrant(path string) Grant { return Grant{Path: path} }
var Base string
type Set []string
func (s *Set) Add(root string) { *s = append(*s, root) }
`
	for name, tc := range map[string]struct{ source, bad, good string }{
		"literal":           {"func probe(root string) { _ = confine.Confinement{Roots: []string{$}} }\n", `"/tmp"`, "root"},
		"constant":          {"func probe(root string) { _ = confine.Confinement{Roots: []string{$}} }\n", "fixed", "root"},
		"by position":       {"func probe(root string) { _ = confine.Confinement{[]string{$}, nil} }\n", `"/tmp"`, "root"},
		"assignment":        {"func probe(c *confine.Confinement, root string) { c.Roots = []string{$} }\n", `"/tmp"`, "root"},
		"element":           {"func probe(c *confine.Confinement, root string) { c.Roots[0] = $ }\n", `"/tmp"`, "root"},
		"append":            {"func probe(c *confine.Confinement, root string) { c.Roots = append(c.Roots, $) }\n", `"/tmp"`, "root"},
		"local variable":    {"func probe(root string) { roots := []string{root}; roots = append(roots, $); _ = confine.Confinement{Roots: roots[:]} }\n", `"/tmp"`, "root"},
		"package variable":  {"func probe() { base = $; _ = confine.Confinement{Roots: []string{base}} }\nvar base string\n", `"/tmp"`, `""`},
		"request":           {"func probe(root string) { confine.DefaultConfinement(confine.Request{Roots: []string{$}}) }\n", `"/tmp"`, "root"},
		"granted write":     {"func probe() { confine.DefaultConfinement(confine.Request{$: []string{fixed}}) }\n", "GrantedWriteRoots", "ReadRoots"},
		"joined constants":  {"func probe(root string) { _ = confine.Confinement{Roots: []string{filepath.Join($, \"work\")}} }\n", `"/tmp"`, "root"},
		"added text":        {"func probe(root string) { _ = confine.Confinement{Roots: []string{$ + root}} }\n", `"/tmp/"`, "root"},
		"parameter":         {"func probe(root string) { launch.Confine([]string{$}) }\n", `"/opt/x"`, "root"},
		"variadic argument": {"func probe(root string) { launch.Bind(launch.Context{}, root, $) }\n", `"/etc"`, "root"},
		"carrying field":    {"func probe(c launch.Context, root string) { c.Files.Written = append(slices.Clone(c.Files.Written), $); c.Run() }\n", `"/etc"`, "root"},
		"call result":       {"func probe(root string) { find := func() string { return $ }; launch.Confine([]string{find()}) }\n", `"/etc"`, "root"},
		"second result":     {"func probe(root string) { find := func() (string, string) { return root, $ }; _, b := find(); launch.Confine([]string{b}) }\n", `"/etc"`, "root"},
		"function value":    {"func probe(root string) { launch.Rooted(func(string) string { return $ }) }\n", `"/etc"`, "root"},
		"function argument": {"func probe(root string) { run := launch.Confine; run([]string{$}) }\n", `"/etc"`, "root"},
		"interface method":  {"func probe(root string) { launch.New().Launch($) }\n", `"/etc"`, "root"},
		"interface result":  {"type at struct{ root string }; func (a at) Find() string { return a.root }; func probe(root string) { launch.From(at{$}) }\n", `"/etc"`, "root"},
		// What one caller gives a shared helper does not reach another.
		"shared helper":     {"func probe(root string) { _ = launch.Same(\"title\"); launch.Confine([]string{launch.Same($)}) }\n", `"/etc"`, "root"},
		"filled list":       {"func probe(root string) { var list, other []string; launch.Fill(&other, \"title\"); launch.Fill(&list, $); launch.Confine(list) }\n", `"/etc"`, "root"},
		"map entry":         {"func probe(root string) { launch.Confine([]string{map[string]string{\"home\": $}[root]}) }\n", `"/etc"`, "root"},
		"map key":           {"func probe(root string) { all := map[string]bool{}; all[$] = true; for each := range all { launch.Confine([]string{each}) } }\n", `"/etc"`, "root"},
		"channel":           {"func probe(root string) { all := make(chan string, 1); all <- $; launch.Confine([]string{<-all}) }\n", `"/etc"`, "root"},
		"through a pointer": {"func probe(root string) { var c confine.Confinement; list := &c.Roots; *list = append(*list, $) }\n", `"/etc"`, "root"},
		"receiver":          {"func probe(root string) { var set launch.Set; set.Add($); launch.Confine(set) }\n", `"/etc"`, "root"},
		"type switch":       {"func show(root any) { switch each := root.(type) { case string: launch.Confine([]string{each}) } }\nfunc probe(root string) { show($) }\n", `"/etc"`, "root"},
		"copied list":       {"func probe(root string) { roots := make([]string, 1); copy(roots, []string{$}); launch.Confine(roots) }\n", `"/etc"`, "root"},
		"copied map":        {"func probe(root string) { all := map[string]string{}; maps.Copy(all, map[string]string{\"home\": $}); launch.Confine([]string{all[root]}) }\n", `"/etc"`, "root"},
		"library value":     {"func probe(root string) { var all sync.Map; all.Store(\"home\", $); each, _ := all.Load(\"home\"); launch.Confine([]string{each.(string)}) }\n", `"/etc"`, "root"},
		"library call":      {"func probe(root string) { launch.Confine([]string{fmt.Sprintf($, root)}) }\n", `"/opt/%s"`, `"%s/opt"`},
		"library list":      {"func probe(root string) { launch.Confine(filepath.SplitList($)) }\n", `"/etc"`, "root"},
		"text of a path":    {"func probe(root string) { launch.Confine([]string{filepath.$(\"/etc/x\")}) }\n", "Dir", "Base"},
		// A field that holds one path is chosen by the code that fills it.
		"one path in a field":     {"func probe(root string) { chosen := $; launch.Run(launch.Grant{Path: chosen}) }\n", `"/etc"`, "root"},
		"a grant made elsewhere":  {"func probe(root string) { launch.Run(launch.NewGrant($)) }\n", `"/etc"`, "root"},
		"a path without a choice": {"func probe(root string) { system := func() string { return $ }; launch.Run(launch.Grant{Path: system()}) }\n", `"/etc"`, "root"},
		"a path handed on":        {"type choice struct{ path string }; func probe(root string) { made := choice{$}; launch.Run(launch.Grant{Path: made.path}) }\n", `"/etc"`, "root"},
		"a path of a package":     {"func probe(root string) { launch.Base = $; launch.Run(launch.Grant{Path: launch.Base}) }\n", `"/etc"`, "root"},
		"a path chosen elsewhere": {"func choose(ask string) string { return ask }; func probe(root string) { launch.Run(launch.Grant{Path: choose(\"/usr\")}, $) }\n", `"/etc"`, "root"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc := argumentCase{"write-roots-are-not-fixed-in-source", "internal/client/policy.go", imports + tc.source, tc.bad, tc.good, 0, map[string]string{
				"lycaon/internal/launch/launch.go": launch,
				"lycaon/internal/confine/guard.go": confineRootsFixture,
				"lycaon/cmd/lycaon/main.go":        engineFixture,
			}}
			tc.atMark().check(t)
		})
	}
}

// A file of another platform has no types here.
func TestWriteRootsOfOtherPlatformsAreNotFixed(t *testing.T) {
	t.Parallel()
	const head = "//go:build plan9\n\npackage client\nimport (\"path/filepath\"; \"github.com/lycaon/lycaon/internal/confine\")\n"
	for name, value := range map[string]string{"append": "append([]string{}, $)", "joined": "[]string{filepath.Join($, \"work\")}"} {
		tc := argumentCase{"write-roots-are-not-fixed-in-source", "internal/client/policy.go", head + "func probe(root string) { _ = confine.Confinement{Roots: " + value + "} }\n", `"/tmp"`, "root", 0, map[string]string{
			"lycaon/internal/client/client.go": "package client\n",
			"lycaon/internal/confine/guard.go": confineRootsFixture,
			"lycaon/cmd/lycaon/main.go":        engineFixture,
		}}
		tc.atMark().runKey(t, name, "internal/client:probe")
	}
}

func TestProjectBoundaries(t *testing.T) {
	t.Parallel()
	t.Run("tools-join-no-single-root", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"tools-join-no-single-root", "internal/tools/use.go",
			"package tools\nimport \"path/filepath\"\nfunc probe(root, resolved string) { _ = filepath.Join($, \"input\") }\n",
			"root", "resolved", 3, map[string]string{
				"lycaon/internal/tools/context.go":                   "package tools\ntype ToolContext struct{}\nfunc (ToolContext) ActiveRootPath() string { return \"\" }\n",
				"lycaon/internal/tools/projectpaths/projectpaths.go": "package projectpaths\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
	})
	t.Run("project-walk-names-no-ecosystem-directories", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"project-walk-names-no-ecosystem-directories", "internal/project/walk.go",
			"package project\nfunc probe(name string) bool { return name == \"$\" }\n",
			"node_modules", ".git", 2, map[string]string{
				"lycaon/internal/sandbox/walk.go":        "package sandbox\nfunc ShouldSkipDir() {}\n",
				"lycaon/internal/repochange/repo.go":     "package repochange\n",
				"lycaon/internal/sourcefeed/feed.go":     "package sourcefeed\n",
				"lycaon/internal/session/session.go":     "package session\n",
				"lycaon/internal/workspace/workspace.go": "package workspace\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
	})
	t.Run("session-has-no-workflow-type-assertions", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"session-has-no-workflow-type-assertions", "internal/session/view.go",
			"package session\ntype state struct{ workflows, other any }\nfunc probe(s state) { _ = s.workflows; _ = s.$.(string) }\n",
			"workflows", "other", 3, nil,
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
	})
	t.Run("one-runtime-evidence-record", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"one-runtime-evidence-record", "internal/client/record.go",
			"package client\ntype Record struct { $ string }\n",
			"Handle", "ID", 2, map[string]string{
				"lycaon/internal/evidence/record.go": "package evidence\ntype Record struct{}\nfunc Resolve() {}\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file)
	})
}
