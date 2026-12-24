package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// reviewCountingGate records whether any native dispatch reached a person
// or rule decision instead of running under the read-only profile.
type reviewCountingGate struct {
	hitl.ApprovalGate
	mu      sync.Mutex
	stopped int
}

func (g *reviewCountingGate) Evaluate(ctx context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	result, err := g.ApprovalGate.Evaluate(ctx, action)
	if result != nil && (result.Gate() != "" || result.Denied) {
		g.mu.Lock()
		g.stopped++
		g.mu.Unlock()
	}
	return result, err
}

type askProgram struct {
	f    *programtest.Fixture
	gate *reviewCountingGate
}

func newAskProgram(t *testing.T) askProgram {
	t.Helper()
	f := newComposedProgramFixture(t)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "approval store", err)
	t.Cleanup(func() { store.Close() })
	gate := &reviewCountingGate{ApprovalGate: settings.NewRuleApprovalGate(store, settingstest.EmptySources())}
	f.Runtime.Executor.Metadata.SetPolicy(toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(f.Boundary), gate))
	f.Configure = func(tc *tools.ToolContext) { tc.Source.AskMode, tc.Source.ReadOnly = true, true }
	testutil.FailErr(t, "seed input", os.WriteFile(filepath.Join(f.Dir, "in.txt"), []byte("b:2\na:1\nt:3\n"), 0o600))
	return askProgram{f: f, gate: gate}
}

// readOnly reports whether one source ran to completion in Ask mode without
// any approval, denial or host refusal, and without creating a file.
func (p askProgram) readOnly(t *testing.T, source string) bool {
	t.Helper()
	before := p.gate.stopped
	raw, err := p.f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run "+source, err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode "+source, json.Unmarshal([]byte(raw), &out))
	written := filepath.Join(p.f.Dir, "out.txt")
	_, statErr := os.Stat(written)
	_ = os.Remove(written)
	return p.gate.stopped == before && out.StopCode == "" && out.Refusal == nil && out.CompletedEffects == 0 && os.IsNotExist(statErr)
}

// An input process substitution is a stream, not a device path. A program
// using one is admitted read-only exactly when the consumer reading an
// ordinary file and every list inside the substitution are each admitted
// read-only on their own. Writes and output substitutions stay reviewed.
func TestInputProcessSubstitutionComposesReadOnlyAdmission(t *testing.T) {
	// Consumers take the stream as a file operand or a path-valued option;
	// the last two stop reading early.
	consumers := []string{
		"cat %s", "wc -l %s", "cut -d: -f1 %s", "sort %s", "paste %s in.txt",
		"comm %s in.txt", "grep t %s", "grep -f %s in.txt", "awk -F: '{print $1}' %s",
		"awk 'NR==FNR{seen[$1]; next} FNR in seen' %s in.txt", "sed -n p %s", "diff %s in.txt",
		"head -n 1 %s", "awk 'NR==1{print; exit}' %s",
	}
	// Lists read in.txt themselves; some also write.
	lists := []string{
		"cat in.txt", "grep -n t in.txt | cut -d: -f1", "sort in.txt", "awk -F: '{print $2}' in.txt",
		"tee out.txt < in.txt", "sort -o out.txt in.txt", "awk '{print > \"out.txt\"}' in.txt", "cat in.txt > out.txt",
	}
	p := newAskProgram(t)
	alone := map[string]bool{}
	for _, list := range lists {
		alone[list] = p.readOnly(t, list)
	}
	readers, writers := 0, 0
	for _, ok := range alone {
		if ok {
			readers++
		} else {
			writers++
		}
	}
	if readers == 0 || writers == 0 {
		t.Fatalf("lists must include read-only and writing forms: %v", alone)
	}
	composed := 0
	for _, consumer := range consumers {
		plain := p.readOnly(t, strings.Replace(consumer, "%s", "in.txt", 1))
		if !plain {
			t.Fatalf("consumer is not read-only on an ordinary file: %s", consumer)
		}
		for _, list := range lists {
			source := strings.Replace(consumer, "%s", "<("+list+")", 1)
			if got, want := p.readOnly(t, source), alone[list]; got != want {
				t.Errorf("%s: read-only=%v, composition of its programs=%v", source, got, want)
			}
			nested := strings.Replace(consumer, "%s", "<(cat <("+list+"))", 1)
			if got, want := p.readOnly(t, nested), alone[list]; got != want {
				t.Errorf("%s: read-only=%v, composition of its programs=%v", nested, got, want)
			}
			composed += 2
		}
	}
	// Writing into a substitution of either direction still names a target
	// the host reviews, even when the list inside only reads.
	for _, list := range lists {
		if !alone[list] {
			continue
		}
		for _, source := range []string{"sort -o >(" + list + ") in.txt", "sort -o <(" + list + ") in.txt"} {
			if p.readOnly(t, source) {
				t.Errorf("%s ran without review", source)
			}
		}
	}
	t.Logf("composed=%d lists=%d (read-only=%d writing=%d) consumers=%d", composed, len(lists), readers, writers, len(consumers))
}
