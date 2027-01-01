package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A result with broken source and with files that are not text lands as the worker
// left it, and the landing says what the syntax check found in the files it
// changed, and nothing of the others.
func TestLandingStatesTheSyntaxOfWhatItLands(t *testing.T) {
	const older, broken = "package app\n\nfunc old( {}\n", "package app\nfunc Ready( {\n"
	h := overlayNewDispositionHarness(t, map[string][]byte{"sound.go": []byte("package app\n"), "old.go": []byte(older), "icon.png": []byte("\x89PNG\x00old"),
		"film.bin": []byte(strings.Repeat("\x00film", promoteConflictMaxFileBytes/4))})
	edits := map[string][]byte{"sound.go": []byte(broken), "new.py": []byte("def f(:\n    pass\n"), "notes.txt": []byte(broken),
		"icon.png": []byte("\x89PNG\x00\r\nnew\xff"), "font.bin": []byte("\x00\x01\xfe"), "clip.bin": []byte(strings.Repeat("\x00clip", promoteConflictMaxFileBytes/4)),
		"film.bin": []byte(strings.Repeat("\x00FILM", promoteConflictMaxFileBytes/4))}
	_, _, handle := h.createWorkerAndRound(t, "w-syntax", "implementer", "write", "job-syntax", []string{"**"}, edits)
	out := &tools.ToolInvocationOut{}
	tc := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: h.parent, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-syntax", UserTurn: 1},
		Source:   tools.InvocationSource{ActiveRootID: h.rootID, Roots: []projectroot.RootRef{{ID: h.rootID, Path: h.primary, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: out},
	}
	_, err := h.reg.Run(t.Context(), "promote_overlay", map[string]any{"overlay_id": handle}, tc)
	testutil.FailErr(t, "land", err)
	for name, want := range edits {
		got, err := os.ReadFile(filepath.Join(h.primary, name))
		testutil.FailErr(t, "read landed file", err)
		if string(got) != string(want) {
			t.Errorf("%s holds %d other bytes than the %d the worker left", name, len(got), len(want))
		}
	}
	tc.StateSyntaxFindings(t.Context())
	details := out.Facts.FeedbackFor(policycode.SyntaxCheckFindings).Details
	found, _ := details["syntax_found"].([]string)
	places, _ := details["syntax_new"].([]string)
	if got := strings.Join(found, " "); len(found) != 2 || !strings.Contains(got, "sound.go") || !strings.Contains(got, "new.py") || len(places) < 2 {
		t.Fatalf("findings = %v", details)
	}
}
