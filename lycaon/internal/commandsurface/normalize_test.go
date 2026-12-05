package commandsurface_test

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/exec"
)

func TestParsePlanCommand(t *testing.T) {
	stages, err := stagesOf(map[string]any{"command": "go version"})
	if err != nil {
		t.Fatalf("ParsePlan: %v", err)
	}
	if len(stages) != 1 || stages[0].Name != "go" {
		t.Fatalf("stages = %#v", stages)
	}
}

func TestParsePlanPipeline(t *testing.T) {
	stages, err := stagesOf(map[string]any{
		"pipeline": []any{"echo hello", "wc -c"},
	})
	if err != nil {
		t.Fatalf("ParsePlan: %v", err)
	}
	if len(stages) != 2 {
		t.Fatalf("stages = %d, want 2", len(stages))
	}
}

func TestParsePlanMutuallyExclusive(t *testing.T) {
	_, err := stagesOf(map[string]any{
		"command":  "go version",
		"pipeline": []any{"echo hi"},
	})
	if !errors.Is(err, commandsurface.ErrArgvConflict) {
		t.Fatalf("err = %v want ErrArgvConflict", err)
	}
}

func TestParsePlanMissing(t *testing.T) {
	_, err := stagesOf(map[string]any{"cwd": "."})
	if !errors.Is(err, commandsurface.ErrArgvRequired) {
		t.Fatalf("err = %v want ErrArgvRequired", err)
	}
}

func TestParsePlanWhitespaceCommand(t *testing.T) {
	_, err := stagesOf(map[string]any{"command": "   "})
	if !errors.Is(err, commandsurface.ErrArgvRequired) {
		t.Fatalf("err = %v want ErrArgvRequired", err)
	}
}

func TestParsePlanEmptyPipeline(t *testing.T) {
	_, err := stagesOf(map[string]any{"pipeline": []any{}})
	if !errors.Is(err, commandsurface.ErrArgvRequired) {
		t.Fatalf("err = %v want ErrArgvRequired", err)
	}
}

func TestParsePlanPipelineShape(t *testing.T) {
	_, err := stagesOf(map[string]any{"pipeline": "echo hi"})
	if !errors.Is(err, commandsurface.ErrPipelineShape) {
		t.Fatalf("err = %v want ErrPipelineShape", err)
	}
}

func TestParsePlanPipelineEmptyElement(t *testing.T) {
	_, err := stagesOf(map[string]any{"pipeline": []any{"echo hi", "  "}})
	if !errors.Is(err, commandsurface.ErrPipelineShape) {
		t.Fatalf("err = %v want ErrPipelineShape", err)
	}
}

func TestPrimaryCommandLinePipeline(t *testing.T) {
	line := commandsurface.PrimaryCommandLine(map[string]any{
		"pipeline": []any{"git log --oneline", "head -20"},
	}, nil)
	if line != "git log --oneline | head -20" {
		t.Fatalf("line = %q", line)
	}
}

func TestPrimaryCommandLineArgv(t *testing.T) {
	stages := []exec.Stage{{Name: "go", Args: []string{"version"}}}
	tests := []struct {
		name string
		args map[string]any
		want string
	}{
		{
			name: "string slice argv",
			args: map[string]any{"argv": []string{"git", "status", "--short"}},
			want: "git status --short",
		},
		{
			name: "any slice argv",
			args: map[string]any{"argv": []any{"npm", "test", "--", "--run"}},
			want: "npm test -- --run",
		},
		{
			name: "non-string word refuses the argv",
			args: map[string]any{"argv": []any{"npm", 3}},
			want: "go version",
		},
		{
			name: "empty argv falls through",
			args: map[string]any{"argv": []any{}},
			want: "go version",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if line := commandsurface.PrimaryCommandLine(tt.args, stages); line != tt.want {
				t.Fatalf("line = %q, want %q", line, tt.want)
			}
		})
	}
}

func TestParsePlanExportFolding(t *testing.T) {
	stages, err := stagesOf(map[string]any{
		"command": "export FOO=bar && go test ./...",
	})
	if err != nil {
		t.Fatalf("ParsePlan: %v", err)
	}
	if len(stages) != 1 {
		t.Fatalf("len(stages) = %d, want 1", len(stages))
	}
	if stages[0].Name != "go" || stages[0].Env["FOO"] != "bar" {
		t.Fatalf("stages[0] = %#v", stages[0])
	}
}

func TestParsePlanExportAloneRejects(t *testing.T) {
	_, err := stagesOf(map[string]any{
		"command": "export FOO=bar",
	})
	if err == nil {
		t.Fatal("expected export alone to reject")
	}
}

func TestJoinCwdVirtualRootsAndRelativeAtPaths(t *testing.T) {
	// Relative @-prefixed redirect paths join under cwd as plain paths.
	planScratch, err := commandsurface.ParsePlan(map[string]any{
		"command": "echo hi > '@scratch/out.txt'",
		"cwd":     "sub",
	})
	if err != nil {
		t.Fatalf("ParsePlan @scratch: %v", err)
	}
	writes := planScratch.InlineWrites()
	if len(writes) != 1 || writes[0].Path != "sub/@scratch/out.txt" {
		t.Fatalf("writes[0].Path = %q, want sub/@scratch/out.txt", writes[0].Path)
	}

	// Non-virtual @-prefixed path is joined under cwd.
	planTypes, err := commandsurface.ParsePlan(map[string]any{
		"command": "echo hi > @types/node/index.d.ts",
		"cwd":     "sub",
	})
	if err != nil {
		t.Fatalf("ParsePlan @types: %v", err)
	}
	writesTypes := planTypes.InlineWrites()
	if len(writesTypes) != 1 || writesTypes[0].Path != "sub/@types/node/index.d.ts" {
		t.Fatalf("writesTypes[0].Path = %q, want sub/@types/node/index.d.ts", writesTypes[0].Path)
	}

	// With empty cwd, a leading @ redirect target is prefixed with ./ so
	// downstream path resolution treats it as a plain relative path.
	planRoot, err := commandsurface.ParsePlan(map[string]any{
		"command": "echo hi > @acme/out.txt",
	})
	if err != nil {
		t.Fatalf("ParsePlan @acme: %v", err)
	}
	writesRoot := planRoot.InlineWrites()
	if len(writesRoot) != 1 || writesRoot[0].Path != "./@acme/out.txt" {
		t.Fatalf("writesRoot[0].Path = %q, want ./@acme/out.txt", writesRoot[0].Path)
	}
}

func stagesOf(args map[string]any) ([]exec.Stage, error) {
	plan, err := commandsurface.ParsePlan(args)
	return plan.Stages, err
}
