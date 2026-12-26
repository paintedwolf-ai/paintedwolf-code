package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type formatHost struct {
	h       *wiring.Harness
	session *wire.Session
}

func (f formatHost) request(t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	var sent bytes.Buffer
	if body != nil {
		testutil.FailErr(t, "encode request", json.NewEncoder(&sent).Encode(body))
	}
	req := httptest.NewRequestWithContext(t.Context(), method, path, &sent)
	req.Header.Set("Authorization", "Bearer "+f.h.APIToken)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.h.Server.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s = %d, want %d: %s", method, path, w.Code, want, w.Body.String())
	}
	if out != nil {
		testutil.FailErr(t, "decode "+path, json.Unmarshal(w.Body.Bytes(), out))
	}
}

// prompt sends one request as the person and returns the failure the chat shows.
func (f formatHost) prompt(t *testing.T) *wire.SessionHostError {
	t.Helper()
	stream, stop, err := f.h.Events.Subscribe(t.Context(), events.Subscription{Project: f.session.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer stop()
	f.request(t, http.MethodPost, "/v1/sessions/"+f.session.ID+"/prompts", map[string]string{"operation_id": uuid.NewString(), "text": "change it"}, http.StatusAccepted, nil)
	wiring.WaitForSessionIdleGate(t, f.h, t.Context(), f.session.ID)
	for {
		select {
		case env := <-stream:
			var event wire.SessionEvent
			if env.Topic == wire.EventTopicSession && json.Unmarshal(env.Data, &event) == nil && event.HostError != nil {
				return event.HostError
			}
		default:
			return nil
		}
	}
}

func (f formatHost) source(rootID string) string {
	return "/v1/projects/" + f.session.ProjectID + "/source?root_id=" + rootID + "&path=" + url.QueryEscape(settingsoverlay.Rel(settingsoverlay.FormatFileName))
}

// lists checks that Den still finds the project, the chat and the file.
func (f formatHost) lists(t *testing.T, rootID string, folder bool) {
	t.Helper()
	f.request(t, http.MethodGet, "/v1/projects", nil, http.StatusOK, nil)
	f.request(t, http.MethodGet, "/v1/projects/"+f.session.ProjectID+"/sessions", nil, http.StatusOK, nil)
	f.request(t, http.MethodGet, "/v1/sessions/"+f.session.ID, nil, http.StatusOK, nil)
	var listing wire.SourceDirListing
	f.request(t, http.MethodGet, "/v1/projects/"+f.session.ProjectID+"/source/browse?root_id="+rootID+"&dir="+settingsoverlay.DirName(), nil, http.StatusOK, &listing)
	if !slices.Contains(listing.Entries, wire.SourceDirEntry{Name: settingsoverlay.FormatFileName, IsDir: folder}) {
		t.Fatalf("file list = %+v, want the format file", listing.Entries)
	}
}

// A project whose format file cannot be used stops the turn before it changes
// anything and shows the person that file. Den finds, opens and saves it,
// after a restart too, and the next turn runs.
func TestThePersonRepairsTheOverlayFormat(t *testing.T) {
	for _, row := range []struct {
		name, body string
		code       wire.NoticeCode
	}{
		{"invalid", "overlay_format: 0\n", wire.NoticeCodeOverlayFormatInvalid},
		{"newer", fmt.Sprintf("overlay_format: %d\n", settingsoverlay.MaxFormat+1), wire.NoticeCodeOverlayFormatUnsupported},
		{"unreadable", "", wire.NoticeCodeOverlayFormatUnreadable},
	} {
		t.Run(row.name, func(t *testing.T) {
			hostDir, dir := t.TempDir(), t.TempDir()
			wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
			wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
			path, folder := settingsoverlay.FormatPath(dir), row.body == ""
			breakFormat := func() {
				if folder {
					testutil.FailErr(t, "put a folder in the file's place", os.MkdirAll(path, 0o755))
					return
				}
				testutil.FailErr(t, "break the format", os.WriteFile(path, []byte(row.body), 0o644))
			}
			start := func(t *testing.T, steps ...wiring.CitableStep) *wiring.Harness {
				return wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(&wiring.CitableScriptLLM{Steps: steps}))
			}
			var session *wire.Session
			var rootID string
			t.Run("before the restart", func(t *testing.T) {
				h := start(t, wiring.CitableStep{
					Command: "printf 'during\\n' > notes.txt",
					Text:    func(modelcall.CompletionRequest) string { breakFormat(); return "" },
				})
				created, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
				testutil.FailErr(t, "create session", err)
				session = created
				wiring.AttachDefaultAmbient(t, h, t.Context(), session.ID)
				h.SeedProgress(t, t.Context(), session.ID)
				f := formatHost{h, session}
				for _, turn := range []string{"the turn the file breaks in", "the next turn"} {
					shown := f.prompt(t)
					if shown == nil || shown.Code != row.code || !strings.Contains(shown.Message, path) {
						t.Fatalf("%s showed %+v, want %s naming %s", turn, shown, row.code, path)
					}
					target := shown.OpenTarget
					if target == nil || !slices.Contains(shown.Actions, wire.NoticeActionOpenFile) || target.ProjectID != session.ProjectID ||
						target.Path != settingsoverlay.Rel(settingsoverlay.FormatFileName) || (target.EntryKind == wire.NavigationEntryKindFolder) != folder {
						t.Fatalf("%s opens %+v by %v, want the format file", turn, target, shown.Actions)
					}
					rootID = target.RootID
				}
				assertContent(t, dir, "notes.txt", "")
				f.lists(t, rootID, folder)
			})

			f := formatHost{start(t, wiring.CitableStep{Command: "printf 'after\\n' > notes.txt"}), session}
			f.lists(t, rootID, folder)
			valid := fmt.Sprintf("overlay_format: %d\n", settingsoverlay.MaxFormat)
			if folder {
				testutil.FailErr(t, "remove the folder", os.Remove(path))
				testutil.FailErr(t, "write a readable file", os.WriteFile(path, []byte("overlay_format: 0\n"), 0o644))
			}
			var opened wire.ProjectSourceReadResponse
			f.request(t, http.MethodGet, f.source(rootID), nil, http.StatusOK, &opened)
			f.request(t, http.MethodPut, "/v1/projects/"+session.ProjectID+"/source", wire.PutProjectSourceRequest{
				OperationID: uuid.NewString(), Path: opened.Path, RootID: rootID, Content: valid, Encoding: opened.Encoding, BaseSHA256: opened.SHA256,
			}, http.StatusOK, nil)
			if shown := f.prompt(t); shown != nil {
				t.Fatalf("the turn after the repair failed: %+v", shown)
			}
			assertContent(t, dir, "notes.txt", "after\n")
		})
	}
}

// When .paintedwolf/ignores.yaml is present without overlay.yaml, the notice
// says the file is missing and offers create_overlay_format; running that
// action creates overlay.yaml through EnsureCurrentFormat and the next turn runs.
func TestThePersonCreatesMissingOverlayFormat(t *testing.T) {
	hostDir, dir := t.TempDir(), t.TempDir()
	wiring.CleanupBundledRuntime(t, filepath.Join(hostDir, "config"))
	wiring.WriteTestProjectApprovalsAllowWrite(t, dir)
	testutil.FailErr(t, "write ignores.yaml", os.WriteFile(filepath.Join(settingsoverlay.Dir(dir), settingsoverlay.BasenameIgnores), []byte("version: 1\n"), 0o644))
	_ = os.Remove(settingsoverlay.FormatPath(dir))

	h := wiring.BuildForTestAt(t, hostDir, wiring.WithLLMClient(&wiring.CitableScriptLLM{
		Steps: []wiring.CitableStep{{Command: "printf 'after\\n' > notes.txt"}},
	}))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	h.SeedProgress(t, t.Context(), sess.ID)

	f := formatHost{h, sess}
	shown := f.prompt(t)
	if shown == nil || shown.Code != wire.NoticeCodeOverlayFormatInvalid || !strings.Contains(shown.Message, "missing") {
		t.Fatalf("missing overlay.yaml showed %+v, want overlay_format_invalid naming missing file", shown)
	}
	if shown.OpenTarget == nil || !slices.Equal(shown.Actions, []wire.NoticeAction{wire.NoticeActionCreateOverlayFormat}) {
		t.Fatalf("missing overlay.yaml actions=%v target=%+v, want [create_overlay_format] with target", shown.Actions, shown.OpenTarget)
	}
	assertContent(t, dir, "notes.txt", "")

	f.request(t, http.MethodPost, "/v1/projects/"+sess.ProjectID+"/roots/"+shown.OpenTarget.RootID+"/overlay-format", nil, http.StatusNoContent, nil)
	if shown := f.prompt(t); shown != nil {
		t.Fatalf("the turn after creating overlay.yaml failed: %+v", shown)
	}
	assertContent(t, dir, "notes.txt", "after\n")

	// If overlay.yaml appears with v2 before the button is clicked, the route
	// writes nothing, preserves the bytes on disk, and returns an open_file
	// notice pointing at the file.
	v2 := "overlay_format: 2\n"
	testutil.FailErr(t, "write v2 overlay.yaml", os.WriteFile(settingsoverlay.FormatPath(dir), []byte(v2), 0o644))
	var refused wire.ErrorResponse
	f.request(t, http.MethodPost, "/v1/projects/"+sess.ProjectID+"/roots/"+shown.OpenTarget.RootID+"/overlay-format", nil, http.StatusConflict, &refused)
	if refused.Code != wire.ApiErrorCodeOverlayFormatInvalid || !slices.Equal(refused.Actions, []wire.NoticeAction{wire.NoticeActionOpenFile}) {
		t.Fatalf("clicking create on existing v2 returned %+v, want overlay_format_invalid with [open_file]", refused)
	}
	if refused.OpenTarget == nil || refused.OpenTarget.ProjectID != sess.ProjectID || refused.OpenTarget.RootID != shown.OpenTarget.RootID || refused.OpenTarget.WorktreeID != "" {
		t.Fatalf("main checkout target = %+v, want project=%s root=%s worktree=''", refused.OpenTarget, sess.ProjectID, shown.OpenTarget.RootID)
	}
	gotBytes, err := os.ReadFile(settingsoverlay.FormatPath(dir))
	testutil.FailErr(t, "read v2 overlay.yaml", err)
	if string(gotBytes) != v2 {
		t.Fatalf("create route modified existing file to %q, want %q", gotBytes, v2)
	}
}
