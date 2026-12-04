package commandsurface_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func evalSingleWordWithScratch(t *testing.T, wordSrc, scratchDir string) string {
	t.Helper()
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader("cmd "+wordSrc), "")
	testutil.FailErr(t, "parse successor "+wordSrc, err)
	call := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if len(call.Args) != 2 {
		t.Fatalf("successor %q parsed into %d args, want 1", wordSrc, len(call.Args)-1)
	}
	cfg := &expand.Config{
		Env: expand.ListEnviron("scratch=" + scratchDir),
	}
	fields, err := expand.Fields(cfg, call.Args[1])
	testutil.FailErr(t, "expand successor "+wordSrc, err)
	if len(fields) != 1 {
		t.Fatalf("successor %q expanded to %q, want 1 field", wordSrc, fields)
	}
	return fields[0]
}

func TestFindRetiredScratchOperandParityWithShippedLexer(t *testing.T) {
	scratchDir := filepath.FromSlash("/state/scratch/chat-1")
	// Every case here is valid in the shipped v1.0.2 argv lexer. We derive the
	// expected match directly from argv.SplitSequence + projectroot.ScratchAddress
	// and verify that FindRetiredScratchOperand agrees and its successor
	// evaluates to the exact same path.
	lines := []string{
		`cat @scratch/notes.txt`,
		`mkdir -p @scratch/x`,
		`ls @Scratch`,
		`ls @SCRATCH`,
		`node @scratch/test-app.mjs`,
		`cat @scr'atch'/x`,
		`cat @scratch'/'x`,
		`cat @scr"atch"/my\ file.txt`,
		`cat @scratch/'a b/c.txt'`,
		`cat @scr'atch'`,
		`cat "@scratch"/x`,
		`cat '@scratch'/x`,
		`cat ""@scratch/x`,
		`cat "@scratch/notes.txt"`,
		`cat '@scratch/notes.txt'`,
		`cat \@scratch/notes.txt`,
		`ls "@Scratch"`,
		`ls '@Scratch'`,
		`grep -e x@scratch/y z`,
		`ls @scratchpad`,
		`ls @scratchpad/x`,
		`npm install @types/node`,
		`npm install @acme/ui`,
		`curl -d @data/body.json http://127.0.0.1:8080`,
		`curl -d @output/result.json http://127.0.0.1:8080`,
	}

	for _, line := range lines {
		t.Run(line, func(t *testing.T) {
			elements, err := argv.SplitSequence(line)
			testutil.FailErr(t, "SplitSequence "+line, err)
			var wantMatch bool
			var wantPath string
			for _, el := range elements {
				for j, arg := range el.Args {
					if j < len(el.Addressed) && el.Addressed[j] {
						if area, rel, ok := projectroot.SessionAddress(arg); ok && area == projectroot.VirtualScratchLabel {
							wantMatch = true
							wantPath, err = projectroot.SessionPath(scratchDir, rel)
							testutil.FailErr(t, "SessionPath "+arg, err)
							break
						}
					}
				}
			}

			got, ok := commandsurface.FindRetiredScratchOperand(map[string]any{"command": line})
			if ok != wantMatch {
				t.Fatalf("FindRetiredScratchOperand(%q) matched=%v (%+v), shipped lexer matched=%v", line, ok, got, wantMatch)
			}
			if ok {
				gotPath := evalSingleWordWithScratch(t, got.Successor, scratchDir)
				if filepath.Clean(gotPath) != filepath.Clean(wantPath) {
					t.Fatalf("successor %q expanded to %q, want %q", got.Successor, gotPath, wantPath)
				}
			}
		})
	}
}

func TestFindRetiredScratchOperandMatchesEscapesRedirectsAndCompounds(t *testing.T) {
	scratchDir := filepath.FromSlash("/state/scratch/chat-1")
	cases := []struct {
		name     string
		args     map[string]any
		wantWord string
		wantSucc string
		wantPath string
	}{
		{
			name:     "escaped letter in label",
			args:     map[string]any{"command": `cat @\scratch/x`},
			wantWord: `@\scratch/x`,
			wantSucc: `"$scratch"/x`,
			wantPath: filepath.Join(scratchDir, "x"),
		},
		{
			name:     "mixed quote with spaces",
			args:     map[string]any{"command": `cat @scr"atch"/my\ file.txt`},
			wantWord: `@scr"atch"/my\ file.txt`,
			wantSucc: `"$scratch"/'my file.txt'`,
			wantPath: filepath.Join(scratchDir, "my file.txt"),
		},
		{
			name:     "stdout redirect",
			args:     map[string]any{"command": "echo hi > @scratch/out.txt"},
			wantWord: "@scratch/out.txt",
			wantSucc: `"$scratch"/out.txt`,
			wantPath: filepath.Join(scratchDir, "out.txt"),
		},
		{
			name:     "append redirect mixed case",
			args:     map[string]any{"command": "echo hi >> @Scratch/out.txt"},
			wantWord: "@Scratch/out.txt",
			wantSucc: `"$scratch"/out.txt`,
			wantPath: filepath.Join(scratchDir, "out.txt"),
		},
		{
			name:     "stdin redirect",
			args:     map[string]any{"command": "cat < @scratch/in.txt"},
			wantWord: "@scratch/in.txt",
			wantSucc: `"$scratch"/in.txt`,
			wantPath: filepath.Join(scratchDir, "in.txt"),
		},
		{
			name:     "stderr redirect",
			args:     map[string]any{"command": "ls 2> @scratch/err.txt"},
			wantWord: "@scratch/err.txt",
			wantSucc: `"$scratch"/err.txt`,
			wantPath: filepath.Join(scratchDir, "err.txt"),
		},
		{
			name:     "compound list before second statement",
			args:     map[string]any{"command": "touch marker && cat @scratch/notes.txt"},
			wantWord: "@scratch/notes.txt",
			wantSucc: `"$scratch"/notes.txt`,
			wantPath: filepath.Join(scratchDir, "notes.txt"),
		},
		{
			name:     "compound if redirect",
			args:     map[string]any{"command": "if true; then echo hi > @scratch/out.txt; fi"},
			wantWord: "@scratch/out.txt",
			wantSucc: `"$scratch"/out.txt`,
			wantPath: filepath.Join(scratchDir, "out.txt"),
		},
		{
			name:     "subshell argument",
			args:     map[string]any{"command": "(cat @scratch/a.txt)"},
			wantWord: "@scratch/a.txt",
			wantSucc: `"$scratch"/a.txt`,
			wantPath: filepath.Join(scratchDir, "a.txt"),
		},
		{
			name:     "pipeline array",
			args:     map[string]any{"pipeline": []any{"sort @scratch/a.txt", "uniq"}},
			wantWord: "@scratch/a.txt",
			wantSucc: `"$scratch"/a.txt`,
			wantPath: filepath.Join(scratchDir, "a.txt"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := commandsurface.FindRetiredScratchOperand(tc.args)
			if !ok {
				t.Fatalf("FindRetiredScratchOperand(%v) = false, want match %q", tc.args, tc.wantWord)
			}
			if got.Word != tc.wantWord || got.Successor != tc.wantSucc {
				t.Fatalf("got = %+v, want Word=%q Successor=%q", got, tc.wantWord, tc.wantSucc)
			}
			gotPath := evalSingleWordWithScratch(t, got.Successor, scratchDir)
			if filepath.Clean(gotPath) != filepath.Clean(tc.wantPath) {
				t.Fatalf("successor %q expanded to %q, want %q", got.Successor, gotPath, tc.wantPath)
			}
		})
	}
}

func TestFindRetiredScratchOperandLeavesShellFormsAlone(t *testing.T) {
	lines := []string{
		`echo hi > "@scratch/out.txt"`,
		`echo hi > '@scratch/out.txt'`,
		`curl -d @"$scratch/body.json" http://127.0.0.1:8080`,
		`x=@scratch/foo`,
		`echo "$scratch/notes.txt"`,
	}

	for _, line := range lines {
		if got, ok := commandsurface.FindRetiredScratchOperand(map[string]any{"command": line}); ok {
			t.Errorf("FindRetiredScratchOperand(%q) matched %+v, want no match", line, got)
		}
	}
}
