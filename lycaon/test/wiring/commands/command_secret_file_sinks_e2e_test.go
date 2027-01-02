package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const sinkSentinel = "sink-sentinel-Vq7rT2mZ9xK4pL8w"

type secretSinkRun struct {
	h       *wiring.Harness
	session string
	dir     string
	script  *wiring.CitableScriptLLM
	// decline answers every card about a secret with no.
	decline bool
	// page is what the recording server answers; empty means "ok".
	page string
}

func newSecretSinkRun(t *testing.T, opts ...wiring.Option) (*secretSinkRun, *wire.Session) {
	t.Helper()
	dir := t.TempDir()
	script := &wiring.CitableScriptLLM{}
	h := wiring.BuildForTest(t, append(opts, wiring.WithLLMClient(script))...)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	wiring.AttachDefaultAmbient(t, h, t.Context(), sess.ID)
	h.SeedProgress(t, t.Context(), sess.ID)
	return &secretSinkRun{h: h, session: sess.ID, dir: dir, script: script}, sess
}

// suppliedReference stores the sentinel the way a person enters it in settings.
func (r *secretSinkRun) suppliedReference(t *testing.T, sess *wire.Session) string {
	t.Helper()
	body, err := json.Marshal(wire.CreateManagedSecretRequest{OperationID: uuid.NewString(), Name: "sink token", Purpose: "file sink test", SecretValue: sinkSentinel})
	testutil.FailErr(t, "encode secret", err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/projects/"+sess.ProjectID+"/secrets", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+r.h.APIToken)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	r.h.Server.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("create secret = %d %s", response.Code, response.Body)
	}
	var created wire.ManagedSecret
	testutil.FailErr(t, "decode secret", json.Unmarshal(response.Body.Bytes(), &created))
	return created.Reference
}

// generatedReference stores the sentinel as host-generated material in a scope.
func (r *secretSinkRun) generatedReference(t *testing.T, sess *wire.Session, scope string) string {
	t.Helper()
	put, err := r.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID: sess.ProjectID, ChatSessionID: r.session, SessionID: r.session, OperationID: uuid.NewString(),
		Name: "sink token", Purpose: "file sink test", Scope: scope, Origin: secretcap.OriginGenerated, Value: sinkSentinel,
		Format: secretcap.FormatAlphanumeric, EntropyBits: 128,
	})
	testutil.FailErr(t, "put secret", err)
	return put.Metadata.Reference
}

func (r *secretSinkRun) seed(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(r.dir, name)
	testutil.FailErr(t, "seed "+name, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func (r *secretSinkRun) file(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+path, err)
	return string(body)
}

func (r *secretSinkRun) logResults(t *testing.T) {
	t.Helper()
	messages, err := r.h.Store.Transcript.GetMessages(t.Context(), r.session)
	testutil.FailErr(t, "messages", err)
	for _, message := range messages {
		if message.Role == wire.MessageRoleTool {
			t.Log(message.Content)
		}
	}
}

type programOutcome struct{ state, stopCode string }

// outcomes reads each command's typed receipt in execution order and fails if
// the supplied value reached the transcript in any form.
func (r *secretSinkRun) outcomes(t *testing.T) []programOutcome {
	t.Helper()
	messages, err := r.h.Store.Transcript.GetMessages(t.Context(), r.session)
	testutil.FailErr(t, "messages", err)
	for _, message := range messages {
		if strings.Contains(message.Content, sinkSentinel) {
			t.Fatalf("supplied value reached the %s transcript", message.Role)
		}
	}
	rows, err := r.h.DB.QueryContext(t.Context(), `SELECT p.state, p.stop_code FROM invocation_programs p JOIN invocation_receipts r ON r.id = p.parent_receipt_id WHERE r.session_id = ? ORDER BY p.rowid`, r.session)
	testutil.FailErr(t, "query programs", err)
	defer rows.Close()
	var outcomes []programOutcome
	for rows.Next() {
		var outcome programOutcome
		testutil.FailErr(t, "scan program", rows.Scan(&outcome.state, &outcome.stopCode))
		outcomes = append(outcomes, outcome)
	}
	testutil.FailErr(t, "read programs", rows.Err())
	return outcomes
}

// A host-generated chat value reaches a local file without a card, through a
// matched line and a numbered line, and never reaches the transcript.
func TestCommandFileSinksResolveAChatGeneratedReference(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	reference := run.generatedReference(t, sess, secretcap.ScopeChat)
	edited := run.seed(t, "edit.env", "TOKEN=old\nkeep\n")
	lines := run.seed(t, "lines.env", "first\nkeep\n")
	run.h.SeedDeliveredEditorReads(t, run.session, "edit.env", "lines.env")
	run.script.Steps = []wiring.CitableStep{
		{Command: "sed -i 's/^TOKEN=old$/TOKEN=" + reference + "/' edit.env"},
		{Command: "sed -i '1s/.*/TOKEN=" + reference + "/' lines.env"},
		{Command: "sed -i 's/^TOKEN=" + reference + "$/TOKEN=rotated/' edit.env"},
	}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
	testutil.FailErr(t, "prompt", err)
	for i, outcome := range run.outcomes(t) {
		if outcome.state != "completed" {
			run.logResults(t)
			t.Fatalf("command %d = %+v", i, outcome)
		}
	}
	if got := run.file(t, lines); got != "TOKEN="+sinkSentinel+"\nkeep\n" {
		t.Fatalf("the numbered line left %d bytes, want the resolved line", len(got))
	}
	// The third call matched the written value.
	if got := run.file(t, edited); got != "TOKEN=rotated\nkeep\n" {
		t.Fatalf("the matched line left %d bytes, want the rotated line", len(got))
	}
}

// An edit keeps what was approved for its file when the new text names a secret,
// so the file outside the project is written and asked about once.
func TestCommandFileSinkKeepsTheApprovalOfItsFile(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	reference := run.generatedReference(t, sess, secretcap.ScopeChat)
	target := filepath.Join(outsideCommandFolder(t), "config.env")
	testutil.FailErr(t, "seed the file", os.WriteFile(target, []byte("TOKEN=old\n"), 0o644))
	run.script.Steps = []wiring.CitableStep{{Command: "sed -i 's/^TOKEN=old$/TOKEN=" + reference + "/' " + target}}
	done := make(chan error, 1)
	go func() {
		_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
		done <- err
	}()
	var cards []string
	testutil.WaitFor(t, "the edit settles", func() bool {
		select {
		case err := <-done:
			testutil.FailErr(t, "prompt", err)
			return true
		default:
		}
		pending, err := run.h.Sessions.Checkpoints.ListPending(t.Context(), run.session, nil)
		if err != nil {
			return false
		}
		for _, card := range pending {
			if !slices.Contains(cards, card.ID) {
				cards = append(cards, card.ID)
				_, err := run.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(run.h.OwnerCtx(t, t.Context()), run.session, card.ID, card.ToolApproval.Plan.RecommendedOptionID)
				testutil.FailErr(t, "allow the edit", err)
			}
		}
		return false
	})
	if got := run.file(t, target); got != "TOKEN="+sinkSentinel+"\n" || len(cards) != 1 {
		run.logResults(t)
		t.Fatalf("after %d cards the file has %d bytes: %+v", len(cards), len(got), run.outcomes(t))
	}
}

// A value a person holds leaves only while their chat is unlocked, so a host that
// cannot verify presence stops at the file screen with the file untouched.
func TestCommandFileSinkKeepsAHeldValueWithoutPresence(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	reference := run.suppliedReference(t, sess)
	target := run.seed(t, "config.env", "TOKEN=old\n")
	run.h.SeedDeliveredEditorReads(t, run.session, "config.env")
	run.script.Steps = []wiring.CitableStep{{Command: "sed -i 's/^TOKEN=old$/TOKEN=" + reference + "/' config.env"}}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
	testutil.FailErr(t, "prompt", err)
	outcomes := run.outcomes(t)
	if len(outcomes) != 1 || outcomes[0].stopCode != "OUTBOUND_SECRET_SCREEN_FAILED" {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	if got := run.file(t, target); got != "TOKEN=old\n" {
		t.Fatalf("file = %q", got)
	}
}

// A value the host did not generate for this chat is not released by policy: the
// file screen raises a card naming the reached write target, and only approval
// lets bytes land.
func TestCommandFileSinkAsksBeforeWritingATrackedSecret(t *testing.T) {
	const before, after = "TOKEN=old\n", "TOKEN=" + sinkSentinel + "\n"
	forms := []struct{ name, command, file, before, after string }{
		{"sed", "sed -i 's/^TOKEN=old$/TOKEN=REFERENCE/' config.env", "config.env", before, after},
		{"here_document", "cat > config.env <<'EOF'\nTOKEN=REFERENCE\nEOF", "config.env", before, after},
		{"echo", "echo 'TOKEN=REFERENCE' > config.env", "config.env", before, after},
		{"comparison", `for g in guess; do yq -i --arg v 'REFERENCE' --arg g "$g" '.same = ($g == $v)' config.yaml; done`, "config.yaml", "same: 1\n", "same: false\n"},
	}
	for i := range 2 * len(forms) {
		form, approved := forms[i/2], i%2 == 1
		name := form.name + "_declined"
		if approved {
			name = form.name + "_approved"
		}
		t.Run(name, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			reference := run.generatedReference(t, sess, secretcap.ScopeProject)
			target := run.seed(t, form.file, form.before)
			run.h.SeedDeliveredEditorReads(t, run.session, form.file)
			command := strings.Replace(form.command, "REFERENCE", reference, 1)
			run.script.Steps = []wiring.CitableStep{{Command: command}}
			done := make(chan error, 1)
			go func() {
				_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
				done <- err
			}()
			kind := wire.CheckpointKindToolApproval
			var card wire.CheckpointEvent
			testutil.WaitFor(t, "the card is pending", func() bool {
				select {
				case err := <-done:
					testutil.FailErr(t, "prompt", err)
					run.logResults(t)
					t.Fatal("the turn ended without a card")
				default:
				}
				pending, err := run.h.Sessions.Checkpoints.ListPending(t.Context(), run.session, &kind)
				if err != nil || len(pending) == 0 {
					return false
				}
				card = pending[0]
				return true
			})
			if run.file(t, target) != form.before {
				t.Fatal("bytes landed before the decision")
			}
			encoded, err := json.Marshal(card)
			testutil.FailErr(t, "encode card", err)
			if strings.Contains(string(encoded), sinkSentinel) {
				t.Fatal("card carries the value")
			}
			shown := card.ToolApproval.Plan.Presentation
			if shown.Command != command || shown.Location == nil || !slices.Equal(shown.Location.SecretNames, []string{"sink token"}) ||
				!strings.HasSuffix(shown.Location.Destination, form.file) {
				t.Fatalf("card does not show the command, its secret and the file: %s", encoded)
			}
			owner := run.h.OwnerCtx(t, t.Context())
			if approved {
				_, err = run.h.Sessions.Checkpoints.(*hitl.Checkpoints).Authority.ResolveApprovalOption(owner, run.session, card.ID, card.ToolApproval.Plan.RecommendedOptionID)
			} else {
				_, err = run.h.Sessions.Checkpoints.ResolveCheckpoint(owner, run.session, card.ID, kind, &hitl.DecisionResult{Approved: false}, nil)
			}
			testutil.FailErr(t, "resolve card", err)
			testutil.FailErr(t, "prompt", <-done)
			want := form.before
			if approved {
				want = form.after
			}
			if got := run.file(t, target); got != want {
				t.Fatalf("file = %q, want %q", got, want)
			}
			run.outcomes(t)
		})
	}
}

// Every form that writes a file meets the same screen: without presence, a value
// that a person holds is not written. A search of the text and a path stop earlier.
func TestCommandWritesNoHeldValueWithoutPresence(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	reference := run.suppliedReference(t, sess)
	existing := run.seed(t, "existing.env", "keep\n")
	const screened, searched, outside = "OUTBOUND_SECRET_SCREEN_FAILED", "SECRET_VALUE_OPAQUE", "SECRET_REFERENCE_OUTSIDE_SINK"
	commands := []string{
		"{ printf 'TOKEN=" + reference + "\\n'; } > redirect.env",
		"printf 'TOKEN=" + reference + "\\n' | tee piped.env",
		"cat <<'EOF' | tee heredoc.env\nTOKEN=" + reference + "\nEOF",
		"sed s/x/y/ > herestring.env <<< 'TOKEN=" + reference + "'",
		"sed -i s/keep/changed/ '" + reference + "'",
	}
	stops := []string{screened, screened, screened, searched, outside}
	for _, command := range commands {
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: command})
	}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
	testutil.FailErr(t, "prompt", err)
	outcomes := run.outcomes(t)
	if len(outcomes) != len(commands) {
		t.Fatalf("outcomes = %d, want %d", len(outcomes), len(commands))
	}
	for i, outcome := range outcomes {
		if outcome.stopCode != stops[i] {
			t.Errorf("%q = %+v, want %s", commands[i], outcome, stops[i])
		}
	}
	for _, name := range []string{"redirect.env", "piped.env", "heredoc.env", "herestring.env"} {
		if body, err := os.ReadFile(filepath.Join(run.dir, name)); err == nil && len(body) > 0 {
			t.Errorf("%s holds %d bytes", name, len(body))
		}
	}
	if got := run.file(t, existing); got != "keep\n" {
		t.Fatalf("existing file = %q", got)
	}
}

// Resolution belongs to one invocation: a later edit in the same program gets its
// own plain value, not the earlier operation's resolved copy.
func TestCommandSecretResolutionStaysWithItsOperation(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	reference := run.generatedReference(t, sess, secretcap.ScopeChat)
	first := run.seed(t, "first.env", "TOKEN=old\n")
	second := run.seed(t, "second.env", "TOKEN=old\n")
	run.h.SeedDeliveredEditorReads(t, run.session, "first.env", "second.env")
	run.script.Steps = []wiring.CitableStep{{Command: "sed -i 's/^TOKEN=old$/TOKEN=" + reference + "/' first.env && sed -i 's/^TOKEN=old$/TOKEN=plain/' second.env"}}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write both")
	testutil.FailErr(t, "prompt", err)
	run.outcomes(t)
	if got := run.file(t, first); got != "TOKEN="+sinkSentinel+"\n" {
		t.Fatalf("first file left %d bytes, want the resolved line", len(got))
	}
	if got := run.file(t, second); got != "TOKEN=plain\n" {
		t.Fatalf("second file left %d bytes, want the plain line", len(got))
	}
}

// A value line-oriented sinks must refuse reaches a document through yq, which
// encodes it for the document's format.
func TestCommandYqArgCarriesAValueLineSinksRefuse(t *testing.T) {
	const multiline = sinkSentinel + "\nsecond line"
	run, sess := newSecretSinkRun(t)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: uuid.NewString(),
		Name: "multiline token", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: multiline,
		Format: secretcap.FormatAlphanumeric, EntropyBits: 128,
	})
	testutil.FailErr(t, "put secret", err)
	reference := put.Metadata.Reference
	lines := run.seed(t, "lines.env", "TOKEN=old\n")
	document := run.seed(t, "settings.json", "{\"name\":\"svc\"}\n")
	run.h.SeedDeliveredEditorReads(t, run.session, "settings.json")
	run.script.Steps = []wiring.CitableStep{
		{Command: "sed -i 's/^TOKEN=old$/TOKEN=" + reference + "/' lines.env"},
		{Command: "yq -i --arg token '" + reference + "' '.token = $token' settings.json"},
		{Command: "yq -i --arg name renamed '.name = $name' settings.json"},
		{Command: "yq -i --arg token value . '" + reference + "'"},
		{Command: "yq -i '.x = \"" + reference + "\"' settings.json"},
	}
	_, err = run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the token")
	testutil.FailErr(t, "prompt", err)
	outcomes := run.outcomes(t)
	want := []string{"SECRET_REFERENCE_VALUE_UNSAFE", "", "", "SECRET_REFERENCE_OUTSIDE_SINK", ""}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	for i, code := range want {
		if outcomes[i].stopCode != code {
			t.Errorf("command %d = %+v, want %q", i, outcomes[i], code)
		}
	}
	if got := run.file(t, lines); got != "TOKEN=old\n" {
		t.Fatalf("line sink left %d bytes", len(got))
	}
	var written map[string]string
	testutil.FailErr(t, "decode document", json.Unmarshal([]byte(run.file(t, document)), &written))
	if written["token"] != multiline || written["x"] != multiline || written["name"] != "renamed" || len(written) != 3 {
		t.Fatalf("document has %d keys; token match %t, x match %t", len(written), written["token"] == multiline, written["x"] == multiline)
	}
}

func grantLoopbackConnect(h *wiring.Harness, chatSessionID string, ports []uint16, grantIDPrefix string) bool {
	if h == nil || h.Server == nil || h.Server.Admin.Capabilities.Installation.Gate == nil {
		return false
	}
	gate := h.Server.Admin.Capabilities.Installation.Gate
	if len(ports) == 0 {
		lp := hitl.LocalPort{AnyPort: true, Connect: true}
		_, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID:            grantIDPrefix,
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: chatSessionID,
			Predicate: hitl.ApprovalGrantPredicate{
				Category:  hitl.ApprovalGrantCategoryLocalPort,
				Pattern:   lp.Pattern(),
				LocalPort: &lp,
			},
		})
		return err == nil
	}
	for _, port := range ports {
		lp := hitl.LocalPort{Port: int(port), Connect: true}
		if _, err := gate.ApplyGrant(hitl.ApprovalGrant{
			ID:            fmt.Sprintf("%s-%d", grantIDPrefix, port),
			Scope:         hitl.ApprovalGrantScopeChat,
			ChatSessionID: chatSessionID,
			Predicate: hitl.ApprovalGrantPredicate{
				Category:  hitl.ApprovalGrantCategoryLocalPort,
				Pattern:   lp.Pattern(),
				LocalPort: &lp,
			},
		}); err != nil {
			return false
		}
	}
	return true
}
