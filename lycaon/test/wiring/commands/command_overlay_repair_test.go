package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// While the overlay's format file is invalid no project rule can be read. A
// program may change the files that repair it, in every form that edits a file,
// and nothing else.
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
				write(marker, invalid)
				write("notes.yaml", kept)
				h := wiring.BuildForTest(t, wiring.WithLLMClient(&wiring.CitableScriptLLM{Steps: []wiring.CitableStep{{Command: form.program + target}}}))
				sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
				testutil.FailErr(t, "create session", err)
				wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
				h.SeedProgress(t, t.Context(), sess.ID)
				h.SeedDeliveredEditorReads(t, sess.ID, target)
				_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "repair the project settings")
				testutil.FailErr(t, "prompt", err)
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
