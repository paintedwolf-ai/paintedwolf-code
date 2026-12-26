package hitl

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramReadsAndNamedReadsBoundaries(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.txt")
	secret := filepath.Join(dir, ".env")
	testutil.FailErr(t, "seed plain", os.WriteFile(plain, []byte("ok\n"), 0o644))
	testutil.FailErr(t, "seed secret", os.WriteFile(secret, []byte("KEY=1\n"), 0o600))

	readAction := ProposedAction{
		Invocation: ActionInvocation{
			Tool:      "command",
			OnlyReads: true,
			Files:     []string{plain},
			NativePathTargets: []NativePathTarget{
				{Path: plain, Write: false},
			},
		},
	}
	outsideDecision := &gate.Decision{
		Primary: api.GateOutsideRootsRead,
		File:    &gate.FileTarget{Path: plain, Mode: gate.ModeRead},
	}

	reads := ProgramReads(readAction, outsideDecision)
	if len(reads) != 1 || reads[0].Sensitive || !reads[0].Unchanged() {
		t.Fatalf("ProgramReads(outside plain) = %+v, want 1 non-sensitive unchanged read", reads)
	}

	// Sensitive file read by an OnlyReads content-reading command is admitted.
	secretAction := ProposedAction{
		Invocation: ActionInvocation{
			Tool:      "command",
			OnlyReads: true,
			Files:     []string{secret},
			NativePathTargets: []NativePathTarget{
				{Path: secret, Write: false},
			},
		},
	}
	secretDecision := &gate.Decision{
		Primary: api.GateSensitiveLocation,
		File:    &gate.FileTarget{Path: secret, Mode: gate.ModeRead, Sensitive: true},
	}
	secretReads := ProgramReads(secretAction, secretDecision)
	if len(secretReads) != 1 || !secretReads[0].Sensitive {
		t.Fatalf("ProgramReads(sensitive file) = %+v, want 1 sensitive read", secretReads)
	}

	// Sensitive file on a names-only or non-OnlyReads command is refused by ProgramReads
	// and omitted by NamedReads.
	namesOnlyAction := secretAction
	namesOnlyAction.Invocation.NativePathTargets = []NativePathTarget{{Path: secret, Write: false, NamesOnly: true}}
	if got := ProgramReads(namesOnlyAction, secretDecision); len(got) != 0 {
		t.Fatalf("ProgramReads(names-only sensitive) = %+v, want empty", got)
	}
	if got := NamedReads(namesOnlyAction, secretDecision); len(got) != 0 {
		t.Fatalf("NamedReads(names-only sensitive) = %+v, want empty", got)
	}

	// Non-read gate reason prevents ProgramReads from opening anything.
	mixedDecision := &gate.Decision{
		Primary:   api.GateOutsideRootsRead,
		Secondary: []api.ApprovalGate{api.GateDestructiveCommand},
		File:      &gate.FileTarget{Path: plain, Mode: gate.ModeRead},
	}
	if got := ProgramReads(readAction, mixedDecision); len(got) != 0 {
		t.Fatalf("ProgramReads(mixed gates) = %+v, want empty", got)
	}
	if got := NamedReads(readAction, mixedDecision); len(got) != 1 {
		t.Fatalf("NamedReads(mixed gates) = %+v, want 1 named read", got)
	}

	// Non-program tool returns nil for ProgramReads.
	nonProgram := readAction
	nonProgram.Invocation.Tool = "read"
	if got := ProgramReads(nonProgram, outsideDecision); len(got) != 0 {
		t.Fatalf("ProgramReads(non-program) = %+v, want empty", got)
	}
}
