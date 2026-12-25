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
	t.Run("write-root-producers-share-one-predicate", func(t *testing.T) {
		t.Parallel()
		tc := argumentCase{
			"write-root-producers-share-one-predicate", "internal/client/policy.go",
			"package client\nimport \"github.com/lycaon/lycaon/internal/confine\"\nfunc probe(root string) { _ = confine.Confinement{Roots: []string{$}} }\n",
			"\"/tmp\"", "root", 3, map[string]string{
				"lycaon/internal/confine/guard.go": "package confine\ntype Confinement struct{ Roots []string }\nfunc AttachedWriteRootRefused() bool { return false }\nfunc prepare() bool { return AttachedWriteRootRefused() }\n",
			},
		}
		tc.checkKey(t, forbiddencalls.Family, tc.file+":probe")
	})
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
