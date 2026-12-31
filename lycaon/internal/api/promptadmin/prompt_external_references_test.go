package promptadmin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	"github.com/lycaon/lycaon/internal/testutil/grantedpath"
	"github.com/lycaon/lycaon/internal/visual"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/api/apitest"
)

func newPromptGate(t *testing.T) (*settings.RuleApprovalGate, *grantedpath.Runtime) {
	t.Helper()
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "NewApprovalStoreAt", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	grantedRT := grantedpath.NewRuntime()
	grantedRT.SetPathGrantsSource(gate.PathGrants)
	return gate, grantedRT
}

func canonPath(t *testing.T, p string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return resolved
}

func TestPromptAdmissionWithExternalReferencesGrantsAccessAndPerceivesImages(t *testing.T) {
	handler, sessions, attachments, sess := newPromptAttachmentRecoveryFixture(t)
	gate, grantedRT := newPromptGate(t)
	handler.Submission.Gate = gate
	handler.Submission.SessionQueries = sessions.Sessions
	handler.Submission.VisualStore = visual.NewMemoryStore()
	handler.Submission.Caps = promptattach.Active()
	handler.Submission.References = &References{Caps: promptattach.Active()}

	tmp := canonPath(t, t.TempDir())
	extFile := filepath.Join(tmp, "dropped.txt")
	testutil.FailErr(t, "write file", os.WriteFile(extFile, []byte("external notes"), 0o644))

	extDir := filepath.Join(tmp, "dropped-dir")
	testutil.FailErr(t, "mkdir", os.Mkdir(extDir, 0o755))

	extImg := filepath.Join(tmp, "dropped.png")
	testutil.FailErr(t, "write img", os.WriteFile(extImg, visual.TestPNG1x1Bytes(), 0o644))

	req := wire.PromptRequest{
		OperationID: uuid.NewString(),
		Text:        "Check these files",
		References: []wire.PromptReferencePart{
			apitest.NewPromptReferenceExternalFile(wire.PromptReferenceExternalFilePart{
				ProjectID: sess.ProjectID,
				Path:      extFile,
			}),
			apitest.NewPromptReferenceExternalFolder(wire.PromptReferenceExternalFolderPart{
				ProjectID: sess.ProjectID,
				Path:      extDir,
			}),
			apitest.NewPromptReferenceExternalFile(wire.PromptReferenceExternalFilePart{
				ProjectID: sess.ProjectID,
				Path:      extImg,
			}),
		},
	}

	response := httptest.NewRecorder()
	prepared, ok := handler.Submission.preparePromptAdmission(
		response, httptest.NewRequest("POST", "/", nil),
		sess.ID, sess, req, attachments, req.Text, req.Text, false,
	)
	if !ok {
		t.Fatalf("preparePromptAdmission failed: code=%d body=%s", response.Code, response.Body.String())
	}

	if len(gate.ListGrants(sess.ID)) != 0 {
		t.Fatal("preparing a prompt installed access before admission")
	}
	installed, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, req.OperationID, prepared.input.ContentParts)
	testutil.FailErr(t, "install submission grants", err)
	defer handler.Submission.revokePromptGrants(t.Context(), installed)

	// Verify grants in GrantedPaths
	if _, ok := grantedRT.Covers(sess.ID, "", extFile, grantedpath.ModeWrite); !ok {
		t.Errorf("file %s was not granted write mode", extFile)
	}
	if _, ok := grantedRT.Covers(sess.ID, "", extDir, grantedpath.ModeWrite); !ok {
		t.Errorf("folder %s was not granted write mode", extDir)
	}
	// Verify directory tree coverage
	childPath := filepath.Join(extDir, "child.txt")
	if _, ok := grantedRT.Covers(sess.ID, "", childPath, grantedpath.ModeWrite); !ok {
		t.Errorf("child %s under folder grant was not covered", childPath)
	}

	// Verify image artifact perception
	if len(prepared.input.ArtifactIDs) != 1 {
		t.Fatalf("expected 1 image artifact ID, got %v", prepared.input.ArtifactIDs)
	}
	artID := prepared.input.ArtifactIDs[0]
	res := handler.Submission.VisualStore.Resolve(t.Context(), sess.ID, artID)
	if !res.IsPresent() {
		t.Fatalf("visual artifact not present: %s", res.Note())
	}
	if res.Meta().Mime != "image/png" {
		t.Fatalf("visual mime = %q want image/png", res.Meta().Mime)
	}

	linked := false
	for _, part := range prepared.input.ContentParts {
		if part.Path == extImg && part.ArtifactID == artID {
			linked = true
		}
	}
	if !linked {
		t.Fatal("image artifact is not bound to its source reference")
	}

	// Verify content parts contains references
	if len(prepared.input.ContentParts) == 0 {
		t.Fatalf("expected ContentParts to be populated")
	}
}

func TestExplicitProtectedFileReferenceHasNoAgentGrant(t *testing.T) {
	handler, _, attachments, sess := newPromptAttachmentRecoveryFixture(t)
	gate, _ := newPromptGate(t)
	handler.Submission.Gate = gate
	handler.Submission.Caps = promptattach.Active()
	handler.Submission.References = &References{Caps: promptattach.Active()}
	state := canonPath(t, t.TempDir())
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_DENY_READ", "")
	file := filepath.Join(state, "reference.txt")
	const content = "selected protected text"
	testutil.FailErr(t, "write selection", os.WriteFile(file, []byte(content), 0o600))
	req := wire.PromptRequest{
		OperationID: uuid.NewString(), Text: "Read the selected lines",
		References: []wire.PromptReferencePart{apitest.NewPromptReferenceExternalFile(
			wire.PromptReferenceExternalFilePart{ProjectID: sess.ProjectID, Path: file},
		)},
	}
	request := httptest.NewRequest("POST", "/", nil)
	prepare := func(request *http.Request) (promptAdmission, bool) {
		return handler.Submission.preparePromptAdmission(
			httptest.NewRecorder(), request, sess.ID, sess, req, attachments, req.Text, req.Text, false,
		)
	}
	if _, ok := prepare(request); ok {
		t.Fatal("protected file admitted without an authenticated person")
	}
	prepared, ok := prepare(request.WithContext(people.WithCaller(t.Context(), testutil.HostOwner())))
	if !ok || !strings.Contains(prepared.input.Text, content) {
		t.Fatalf("explicit file reference did not deliver the selected text: admitted=%v", ok)
	}
	installed, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, req.OperationID, prepared.input.ContentParts)
	testutil.FailErr(t, "apply prompt grants", err)
	if len(installed) != 0 || len(gate.ListGrants(sess.ID)) != 0 {
		t.Fatal("protected file reference granted subsequent agent access")
	}
}

type memoryChatGrantStore struct {
	recorded   map[string]hitl.ApprovalGrant
	calls      int
	failOnCall int
	failErr    error
}

func (m *memoryChatGrantStore) RecordChatGrant(_ context.Context, _ string, grant hitl.ApprovalGrant) error {
	m.calls++
	if m.failOnCall > 0 && m.calls == m.failOnCall {
		return m.failErr
	}
	if m.recorded == nil {
		m.recorded = map[string]hitl.ApprovalGrant{}
	}
	m.recorded[grant.ID] = grant
	return nil
}

func (m *memoryChatGrantStore) ForgetChatGrant(_ context.Context, id string) (bool, error) {
	if _, ok := m.recorded[id]; !ok {
		return false, nil
	}
	delete(m.recorded, id)
	return true, nil
}

func TestPromptGrantRollbackPreservesAnotherSubmission(t *testing.T) {
	handler, _, _, sess := newPromptAttachmentRecoveryFixture(t)
	handler.Submission.SessionQueries = handler.Attachments.SessionQueries
	gate, grantedRT := newPromptGate(t)
	chatStore := &memoryChatGrantStore{}
	handler.Submission.Gate = gate
	handler.Submission.ChatGrants = chatStore
	path := filepath.Join(canonPath(t, t.TempDir()), "notes.txt")
	parts := []wire.MessageContentPart{{Path: path, ReferenceKind: wire.MessageReferenceKindExternalFile}}
	first, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, uuid.NewString(), parts)
	testutil.FailErr(t, "first grant", err)
	second, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, uuid.NewString(), parts)
	testutil.FailErr(t, "second grant", err)
	if len(chatStore.recorded) != 2 {
		t.Fatalf("persisted chat grants = %d, want 2", len(chatStore.recorded))
	}
	// Listed in gate with canonical path predicate.
	listed := gate.ListGrants(sess.ID)
	if len(listed) != 2 {
		t.Fatalf("ListGrants = %d, want 2", len(listed))
	}
	for _, g := range listed {
		if g.Predicate.Category != hitl.ApprovalGrantCategoryPath || g.Predicate.Path == nil ||
			g.Predicate.Path.Path != pathgrant.Canonical(path) || g.Predicate.Path.Access != pathgrant.AccessWrite || g.Predicate.Path.Tree {
			t.Fatalf("unexpected prompt reference grant shape: %+v", g)
		}
	}
	// Rollback of second submission removes only second's grant from gate and persisted store.
	handler.Submission.revokePromptGrants(t.Context(), second)
	if _, ok := grantedRT.Covers(sess.ID, "", path, grantedpath.ModeWrite); !ok {
		t.Fatal("rollback revoked another submission's grant")
	}
	if len(chatStore.recorded) != 1 || len(gate.ListGrants(sess.ID)) != 1 {
		t.Fatalf("after second rollback: persisted=%d listed=%d, want 1 each", len(chatStore.recorded), len(gate.ListGrants(sess.ID)))
	}
	// Revoking first removes remaining access cleanly.
	handler.Submission.revokePromptGrants(t.Context(), first)
	if _, ok := grantedRT.Covers(sess.ID, "", path, grantedpath.ModeWrite); ok {
		t.Fatal("refused submission retained access")
	}
	if len(chatStore.recorded) != 0 || len(gate.ListGrants(sess.ID)) != 0 {
		t.Fatalf("after full revoke: persisted=%d listed=%d, want 0", len(chatStore.recorded), len(gate.ListGrants(sess.ID)))
	}

	// Multi-reference install failure on the second persistence call must compensate
	// the first grant while keeping an unrelated submission's grant intact.
	kept, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, uuid.NewString(), parts)
	testutil.FailErr(t, "kept grant", err)
	otherDir := canonPath(t, t.TempDir())
	pathA := filepath.Join(otherDir, "first.txt")
	pathB := filepath.Join(otherDir, "second.txt")
	chatStore.calls = 0
	chatStore.failOnCall = 2
	chatStore.failErr = errors.New("injected second grant persistence failure")
	if _, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, uuid.NewString(), []wire.MessageContentPart{
		{Path: pathA, ReferenceKind: wire.MessageReferenceKindExternalFile},
		{Path: pathB, ReferenceKind: wire.MessageReferenceKindExternalFile},
	}); err == nil || !strings.Contains(err.Error(), "injected second grant persistence failure") {
		t.Fatalf("multi-reference grant with second failure = %v, want injected persistence error", err)
	}
	chatStore.failOnCall = 0
	if _, ok := grantedRT.Covers(sess.ID, "", pathA, grantedpath.ModeWrite); ok {
		t.Fatal("failed multi-reference install left first path grant active")
	}
	if _, ok := grantedRT.Covers(sess.ID, "", pathB, grantedpath.ModeWrite); ok {
		t.Fatal("failed multi-reference install left second path grant active")
	}
	if _, ok := grantedRT.Covers(sess.ID, "", path, grantedpath.ModeWrite); !ok {
		t.Fatal("failed multi-reference rollback revoked independent submission's grant")
	}
	if len(chatStore.recorded) != 1 || len(gate.ListGrants(sess.ID)) != 1 {
		t.Fatalf("after failed multi-reference compensation: persisted=%d listed=%d, want 1 each", len(chatStore.recorded), len(gate.ListGrants(sess.ID)))
	}
	handler.Submission.revokePromptGrants(t.Context(), kept)

	if _, err := handler.Submission.grantPromptReferences(t.Context(), "", uuid.NewString(), []wire.MessageContentPart{
		{Path: path, ReferenceKind: wire.MessageReferenceKindExternalFile},
		{Path: "relative.txt", ReferenceKind: wire.MessageReferenceKindExternalFile},
	}); err == nil {
		t.Fatal("expected relative external reference grant to fail")
	}
	handler.Submission.Gate = nil
	if _, err := handler.Submission.grantPromptReferences(t.Context(), sess.ID, uuid.NewString(), parts); err == nil {
		t.Fatal("expected nil Gate to refuse external reference grants")
	}
}

func TestReadReferenceImageValidatesProjectRootFile(t *testing.T) {
	var deps apitestdeps.Deps
	apitestdeps.Fill(t, &deps)
	rootDir := canonPath(t, t.TempDir())
	p, err := projecttest.CreateWithRoot(t.Context(), deps.Projects, rootDir)
	testutil.FailErr(t, "create project", err)
	rootID := p.Roots[0].ID

	testutil.FailErr(t, "write png", os.WriteFile(filepath.Join(rootDir, "pic.png"), visual.TestPNG1x1Bytes(), 0o644))
	testutil.FailErr(t, "write text", os.WriteFile(filepath.Join(rootDir, "notes.txt"), []byte("hello"), 0o644))

	refs := &References{Caps: promptattach.Active(), Projects: deps.Projects}
	refDeps := refs.ReferenceDepsForProject(t.Context(), &wire.Session{ID: "sess-1", ProjectID: p.ID}, p)
	raw, mime, err := refDeps.ReadImage(p.ID, rootID, "pic.png")
	testutil.FailErr(t, "read reference image", err)
	if mime != "image/png" || len(raw) == 0 {
		t.Fatalf("got mime=%q len=%d, want image/png", mime, len(raw))
	}
	if _, _, err := refDeps.ReadImage("missing-project", rootID, "pic.png"); err == nil {
		t.Fatal("expected missing project error")
	}
	if _, _, err := refDeps.ReadImage(p.ID, rootID, "missing.png"); err == nil {
		t.Fatal("expected missing file error")
	}
	if _, _, err := refDeps.ReadImage(p.ID, rootID, "notes.txt"); err == nil {
		t.Fatal("expected non-image file error")
	}
}
