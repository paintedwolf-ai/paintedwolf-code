package managedwrite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/managedwrite"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Each value has parts that no spelling changes, so a part that shows up
// anywhere is a leak.
var unusualSecrets = map[string]struct {
	value string
	parts []string
	// spelled is how a file may have stated the value before the edit.
	spelled map[string]string
}{
	"several lines": {
		value: "-----BEGIN SYNTHETIC-----\nfirst-PartA1b2C3\nsecond-PartE5f6G7\n-----END SYNTHETIC-----",
		parts: []string{"PartA1b2C3", "PartE5f6G7"},
		spelled: map[string]string{
			"yaml": "|-\n    -----BEGIN SYNTHETIC-----\n    first-PartA1b2C3\n    second-PartE5f6G7\n    -----END SYNTHETIC-----",
			"toml": "\"\"\"\n-----BEGIN SYNTHETIC-----\nfirst-PartA1b2C3\nsecond-\\\n   PartE5f6G7\n-----END SYNTHETIC-----\"\"\"",
		},
	},
	"long": {
		value: strings.Repeat("word-PartQ7r8 ", 30) + "end-PartS9t0",
		parts: []string{"PartQ7r8", "PartS9t0"},
		spelled: map[string]string{
			"yaml": ">-\n    " + strings.Repeat("word-PartQ7r8 word-PartQ7r8 word-PartQ7r8\n    ", 10) + "end-PartS9t0",
			"toml": `"""` + strings.Repeat("word-PartQ7r8 \\\n  ", 30) + `end-PartS9t0"""`,
		},
	},
	"control characters": {
		value: "head-PartU1v2\x1b\x7f\u0085\u2028\\u2028'\"\ttail-PartW3x4",
		parts: []string{"PartU1v2", "PartW3x4"},
		spelled: map[string]string{
			"yaml": `"head-PartU1v2\e\x7F\N\L\\u2028'\"\ttail-PartW3x4"`,
			"toml": `"head-PartU1v2\u001B\u007F\u0085\u2028\\u2028'\"\ttail-PartW3x4"`,
			"json": `"head-PartU1v2\u001B\u007F\u0085\u2028\u005cu2028\u0027\"\u0009tail-PartW3x4"`,
		},
	},
}

var secretFiles = map[string]struct {
	text   string
	decode func([]byte, any) error
}{
	"yaml": {"# top\ndb:\n  user: a # who\n  key: VALUE\n  port: 1\n", yaml.Unmarshal},
	"toml": {"# top\n[db]\nuser = \"a\" # who\nkey = VALUE\nport = 1\n", toml.Unmarshal},
	"json": {"{\n  \"db\": {\"user\": \"a\", \"key\": VALUE, \"port\": 1}\n}\n", json.Unmarshal},
}

// approvingGate is a person who approves what the review shows.
type approvingGate struct {
	native.ContentReview
	shown *bytes.Buffer
}

func (g approvingGate) PrepareReview(context.Context, string, projectpaths.Resolved, tools.ToolContext) (native.ContentReview, error) {
	return g, nil
}

func (g approvingGate) ApproveText(_ context.Context, before *string, after string, tc tools.ToolContext) (string, error) {
	shown := tc.Effects.Secrets.ReferenceEchoes(after)
	g.shown.WriteString(tc.Effects.Secrets.ReferenceEchoes(*before) + shown)
	return tc.Effects.Secrets.RestoreReviewed(shown, *before, after)
}

// A secret written into a structured file is a reference in the approval, the
// review, the record, an error and the log, and is found in the file later.
// The file still holds the value itself.
func TestAWrittenSecretIsHiddenWhateverItHolds(t *testing.T) {
	for format, file := range secretFiles {
		for name, secret := range unusualSecrets {
			t.Run(format+"/"+name, func(t *testing.T) {
				run := newSecretRun(t, format, secret.value)
				run.write(t, strings.Replace(file.text, "VALUE", `"placeholder"`, 1))
				run.yq(t, "--arg", "v", run.unusual, ".db.key = $v")
				disk := run.disk(t)
				var held struct{ DB struct{ User, Key string } }
				testutil.FailErr(t, "decode the file", file.decode(disk, &held))
				if held.DB.Key != secret.value || held.DB.User != "a" {
					t.Fatalf("the file holds another value than the secret (%d bytes for %d)", len(held.DB.Key), len(secret.value))
				}
				exposure.Absent(t, run.matcher.RedactString(t.Context(), string(disk)), secret.parts...)

				// The next write replaces it and fails while it names the file's text.
				run.reviewError = errors.New("near " + string(disk))
				run.yq(t, "--arg", "old", run.unusual, "--arg", "v", run.plain, "select(.db.key == $old) | .db.key = $v")
				run.reviewError = nil

				if spelled := secret.spelled[format]; spelled != "" {
					run.write(t, strings.Replace(file.text, "VALUE", spelled, 1))
					run.yq(t, "--arg", "old", run.unusual, "--arg", "v", run.plain, "select(.db.key == $old) | .db.key = $v")
					testutil.FailErr(t, "decode the rotated file", file.decode(run.disk(t), &held))
					if held.DB.Key != "plain-replacement-value" {
						t.Fatal("the old value was not replaced")
					}
				}
				exposure.Absent(t, run.seen(t), secret.parts...)
			})
		}
	}
}

type secretRun struct {
	*managedWriteTestEnv
	path, unusual, plain string
	matcher              *secretmatch.Matcher
	out                  tools.ToolInvocationOut
	shown                bytes.Buffer
	reviewError          error
}

func newSecretRun(t *testing.T, format, value string) *secretRun {
	t.Helper()
	run := &secretRun{managedWriteTestEnv: newManagedWriteTestEnv(t)}
	run.path = filepath.Join(run.root, "config."+format)
	secrets := testsecret.New(t, "proj-1", "root-1", "sess-1")
	run.unusual = secrets.Put(t, "unusual", value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	run.plain = secrets.Put(t, "plain", "plain-replacement-value", secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	run.deps.Resolver = managedwrite.ResolverFunc(func(ctx context.Context, tc tools.ToolContext, req managedwrite.ResolveRequest) (*secretcap.Resolution, error) {
		args := map[string]any{}
		for i, op := range req.Operands {
			args[string(op.Role)+strconv.Itoa(i)] = secretmatch.ReferenceToken(op.ID)
		}
		return secrets.Service.Resolve(ctx, args, secretcap.ResolveContext{
			ProjectID: tc.Identity.ProjectID, ChatSessionID: tc.ChatSessionID(), SessionID: tc.Identity.SessionID,
			ToolName: req.Command, ToolCallID: tc.Identity.ToolCallID,
		})
	})
	run.tc.Effects.Out = &run.out
	run.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			run.shown.WriteString(change.Preview.Before + change.Preview.After)
		}
		return run.reviewError
	}
	run.deps.Write.ContentApply = approvingGate{shown: &run.shown}

	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build the matcher", err)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name: "unusual", Container: "managed secret", Secret: value, RuleID: secretmatch.ManagedRuleID, Title: secretmatch.ManagedRuleTitle,
			Source: secretmatch.SourceRememberedMatch, Reference: run.unusual, NonDisclosable: true,
		}}
	})
	run.matcher = matcher

	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&run.shown, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return run
}

func (r *secretRun) write(t *testing.T, text string) {
	t.Helper()
	testutil.FailErr(t, "write the file", os.WriteFile(r.path, []byte(text), 0o600))
}

func (r *secretRun) disk(t *testing.T) []byte {
	t.Helper()
	text, err := os.ReadFile(r.path)
	testutil.FailErr(t, "read the file", err)
	return text
}

func (r *secretRun) yq(t *testing.T, words ...string) {
	t.Helper()
	bound, fields := bindCommand(t, "yq", append(append([]string{"yq", "-i"}, words...), filepath.Base(r.path))...)
	request, err := managedwrite.ParseYqRequest(bound, fields)
	testutil.FailErr(t, "parse yq", err)
	_, err = managedwrite.Execute(t.Context(), r.deps, r.tc, request)
	if r.reviewError == nil {
		testutil.FailErr(t, "run yq", err)
		return
	}
	if err == nil {
		t.Fatal("a refused review was saved")
	}
	r.shown.WriteString(err.Error())
}

// seen is everything a person, the record and the log got.
func (r *secretRun) seen(t *testing.T) string {
	t.Helper()
	edits, err := json.Marshal(r.out.FileEdits)
	testutil.FailErr(t, "encode the recorded edits", err)
	if len(r.out.FileEdits) == 0 || r.shown.Len() == 0 {
		t.Fatal("nothing was recorded or shown")
	}
	return r.shown.String() + string(edits)
}
