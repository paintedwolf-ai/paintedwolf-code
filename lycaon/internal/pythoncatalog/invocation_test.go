package pythoncatalog

import (
	"slices"
	"testing"
)

func TestValidateDirectToolArgs(t *testing.T) {
	t.Parallel()

	// Valid code mode with cwd and args preserved verbatim
	req, err := ValidateDirectToolArgs(map[string]any{
		"code": "import sys; print(sys.argv[1:])",
		"cwd":  "@repo/sub",
		"args": []any{"--flag", "$HOME", "a b"},
	})
	if err != nil {
		t.Fatalf("ValidateDirectToolArgs(code): %v", err)
	}
	if req.Mode != ModeCode || req.Cwd != "@repo/sub" || !slices.Equal(req.Args, []string{"--flag", "$HOME", "a b"}) {
		t.Fatalf("unexpected code req: %+v", req)
	}

	// Valid script mode with []string args
	req, err = ValidateDirectToolArgs(map[string]any{
		"script": "scripts/build.py",
		"args":   []string{"-v", "--out=a.xlsx"},
	})
	if err != nil || req.Mode != ModeScript || req.Script != "scripts/build.py" {
		t.Fatalf("ValidateDirectToolArgs(script) = (%+v, %v)", req, err)
	}

	// Valid module mode
	req, err = ValidateDirectToolArgs(map[string]any{
		"module": "pytest",
		"args":   []any{"-q", "tests/test_app.py"},
	})
	if err != nil || req.Mode != ModeModule || req.Module != "pytest" {
		t.Fatalf("ValidateDirectToolArgs(module) = (%+v, %v)", req, err)
	}

	// Invalid cases
	invalid := []map[string]any{
		nil,
		{},
		{"code": "print(1)", "script": "a.py"},
		{"script": "a.py", "module": "pytest"},
		{"code": "   "},
		{"script": ""},
		{"module": 123},
		{"code": "print(1)", "cwd": 42},
		{"code": "print(1)", "args": "not-a-slice"},
		{"code": "print(1)", "args": []any{"ok", 7}},
		{"code": "print(1)", "purpose": 123},
		{"code": "print(1)", "unknown": true},
	}
	for i, args := range invalid {
		if _, err := ValidateDirectToolArgs(args); err == nil {
			t.Errorf("case %d (%v): expected error, got nil", i, args)
		}
	}
}

func TestValidateDirectToolArgsPurposeIgnoredInRequest(t *testing.T) {
	t.Parallel()

	without, err := ValidateDirectToolArgs(map[string]any{
		"code": "print(1)",
		"cwd":  "@repo",
		"args": []string{"--flag"},
	})
	if err != nil {
		t.Fatalf("without purpose: %v", err)
	}
	for _, purpose := range []string{"Summarize Q4 sales", "   ", ""} {
		with, err := ValidateDirectToolArgs(map[string]any{
			"code":    "print(1)",
			"cwd":     "@repo",
			"args":    []string{"--flag"},
			"purpose": purpose,
		})
		if err != nil {
			t.Fatalf("with purpose %q: %v", purpose, err)
		}
		if with.Mode != without.Mode || with.Code != without.Code || with.Script != without.Script ||
			with.Module != without.Module || with.Cwd != without.Cwd || !slices.Equal(with.Args, without.Args) {
			t.Fatalf("purpose %q altered execution request: got %+v, want %+v", purpose, with, without)
		}
	}
}
