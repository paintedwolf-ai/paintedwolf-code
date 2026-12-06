package invocation

import "testing"

func TestToolArgsDigestIgnoresPythonPurpose(t *testing.T) {
	t.Parallel()

	base, err := ToolArgsDigest("python", map[string]any{"code": "print(1)", "cwd": "@repo"})
	if err != nil {
		t.Fatalf("base digest: %v", err)
	}
	for _, args := range []map[string]any{
		{"code": "print(1)", "cwd": "@repo", "purpose": "Count rows"},
		{"code": "print(1)", "cwd": "@repo", "purpose": "Reworded purpose"},
		{"code": "print(1)", "cwd": "@repo", "purpose": "   "},
	} {
		got, err := ToolArgsDigest("python", args)
		if err != nil {
			t.Fatalf("digest(%v): %v", args, err)
		}
		if got != base {
			t.Fatalf("python digest with purpose %q = %s, want %s", args["purpose"], got, base)
		}
	}

	otherA, err := ToolArgsDigest("command", map[string]any{"command": "echo hi", "purpose": "one"})
	if err != nil {
		t.Fatalf("otherA digest: %v", err)
	}
	otherB, err := ToolArgsDigest("command", map[string]any{"command": "echo hi", "purpose": "two"})
	if err != nil {
		t.Fatalf("otherB digest: %v", err)
	}
	if otherA == otherB {
		t.Fatal("non-python tools must retain all arguments in ToolArgsDigest")
	}
}
