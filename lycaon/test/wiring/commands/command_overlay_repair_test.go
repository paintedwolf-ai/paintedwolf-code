package commands

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// When the overlay's format file breaks during a turn no project rule can be
// read. The turn may still repair that file, in every form that edits a file
// and with the person's consent, and may change nothing else.
func TestCommandRepairsAnInvalidOverlayFormat(t *testing.T) {
	marker := settingsoverlay.Rel(settingsoverlay.FormatFileName)
	const invalid, valid, kept = "overlay_format: 0\n", "overlay_format: 3\n", "before\n"
	forms := []struct{ name, program string }{
		{"redirect", "printf 'overlay_format: 3\\n' > "},
		{"tee", "printf 'overlay_format: 3\\n' | tee "},
		{"sed", "sed -i 's/^.*$/overlay_format: 3/' "},
		{"yq", "yq -i '.overlay_format = 3' "},
	}
	for _, form := range forms {
		for _, repairs := range []bool{true, false} {
			name, target := form.name+"/other_file", "notes.yaml"
			if repairs {
				name, target = form.name+"/repair", marker
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				write := func(rel, body string) {
					path := filepath.Join(dir, rel)
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "seed "+rel, os.WriteFile(path, []byte(body), 0o644))
				}
				write(marker, valid)
				write("notes.yaml", kept)
				h := wiring.BuildForTest(t, wiring.WithLLMClient(&wiring.CitableScriptLLM{Steps: []wiring.CitableStep{
					{Command: "true", Text: func(modelcall.CompletionRequest) string { write(marker, invalid); return "" }},
					{Command: form.program + target},
				}}))
				sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
				testutil.FailErr(t, "create session", err)
				wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
				h.SeedProgress(t, t.Context(), sess.ID)
				h.SeedDeliveredEditorReads(t, sess.ID, target)
				run := &reviewScopeRun{h: h, session: sess.ID, path: filepath.Join(dir, target)}
				ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
				defer cancel()
				run.promptAnswering(t, ctx, true, func() {})
				for rel, want := range map[string]string{marker: map[bool]string{true: valid, false: invalid}[repairs], "notes.yaml": kept} {
					got, err := os.ReadFile(filepath.Join(dir, rel))
					testutil.FailErr(t, "read "+rel, err)
					if string(got) != want {
						t.Errorf("%s = %q, want %q", rel, got, want)
					}
				}
			})
		}
	}
}
