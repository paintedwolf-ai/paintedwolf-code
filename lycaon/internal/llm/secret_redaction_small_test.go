package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"math/rand/v2"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestModelScreenRefusesAnExceptionWithdrawnDuringReview(t *testing.T) {
	matcher := modelScreenMatcher(t)
	hits := matcher.ScreenContext(t.Context(), modelScreenGitHubToken)
	if len(hits) != 1 {
		t.Fatal("fixture was not detected")
	}
	active := true
	matcher.SetIgnoredSource(func(ctx context.Context) map[secretmatch.SecretFingerprint]bool {
		return map[secretmatch.SecretFingerprint]bool{hits[0].Fingerprint: active && secretmatch.AskAttributionFrom(ctx).ProjectID == "proj-1"}
	})
	asked := false
	screen := NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		asked = true
		active = false
		return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
	})
	request := modelSecretRequest()
	request.Messages[0].Content += "\nAWS_ACCESS_KEY_ID=AKIAQYJK5TXV4NZR7SGB"
	_, err := screen.Screen(t.Context(), ScreenDestination{ID: "provider"}, request)
	if !asked || !errors.Is(err, ErrModelRequestSecretScreenFailed) {
		t.Fatalf("stale release: asked=%v err=%v", asked, err)
	}
}

// A file tool serializes what it read as a JSON string before any screen sees
// it, so a managed value with a quote or backslash reaches storage in its
// escaped spelling. That spelling is still the value.
func TestStorageReferencesAManagedValueInsideASerializedToolResult(t *testing.T) {
	for name, secret := range map[string]string{
		"backslash":        `Az7\Kp9!Tr2zz`,
		"double quote":     `pa"ss-word-9911`,
		"gcp key fragment": `"private_key": "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBg"`,
	} {
		t.Run(name, func(t *testing.T) {
			matcher := modelScreenMatcher(t)
			matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
				evidence := liveManagedEvidence()
				evidence.Secret = secret
				return []secretmatch.HarvestedValue{evidence}
			})
			var serialized bytes.Buffer
			encoder := json.NewEncoder(&serialized)
			encoder.SetEscapeHTML(false)
			testutil.FailErr(t, "encode read result", encoder.Encode(map[string]any{
				"path": "config/settings.py", "mode": "content", "content": "1\tDB_PASSWORD=" + secret + "\n2\tPORT=3000",
			}))
			msg := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "read", Content: serialized.String()}}

			stored, changed := RedactMessageForStorage(context.Background(), matcher, msg)

			quoted, _ := json.Marshal(secret)
			if !changed || strings.Contains(stored.ToolResult.Content, strings.Trim(string(quoted), `"`)) {
				t.Fatalf("the escaped spelling reached storage: %s", stored.ToolResult.Content)
			}
			var result map[string]any
			testutil.FailErr(t, "decode stored result", json.Unmarshal([]byte(stored.ToolResult.Content), &result))
			if result["content"] != "1\tDB_PASSWORD="+valueReference+"\n2\tPORT=3000" {
				t.Fatalf("content = %q, want the reference in place of the value", result["content"])
			}
			if stored.HostSecretRedaction.References() != 1 {
				t.Fatalf("references = %d, want the one replacement recorded as a reference", stored.HostSecretRedaction.References())
			}
		})
	}
}

func redactedSpan(kind api.RedactionKind) *api.HostSecretRedactionMeta {
	return api.NewHostSecretRedactionMeta([]api.RedactedSpan{{Field: "content", Start: 0, Length: 10, Kind: kind}})
}

func TestHostSecretRedactionNoticeUsesStructuredProvenance(t *testing.T) {
	literal := []api.Message{{Role: api.MessageRoleTool, Content: "literal [REDACTED] {{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}} text"}}
	if got := AppendHostSecretRedactionNotice(literal); len(got) != 1 {
		t.Fatalf("literal marker triggered host notice: %+v", got)
	}

	marked := []api.Message{{
		Role: api.MessageRoleTool, Content: "token=[REDACTED]",
		HostSecretRedaction: redactedSpan(api.RedactionKindSecret),
	}}
	got := AppendHostSecretRedactionNotice(marked)
	if len(got) != 2 || got[1].Role != api.MessageRoleSystem || got[1].Content != HostSecretRedactionNotice(true, false) {
		t.Fatalf("notice projection = %+v", got)
	}
	if got[1].Kind != api.MessageKindHostSecretRedactionNotice || got[1].HostSecretRedaction != nil {
		t.Fatalf("notice identity/provenance = %+v", got[1])
	}
	if again := appendHostSecretRedactionNotice(got, secretReplacements{redactions: 2}); len(again) != len(got) {
		t.Fatalf("notice projection duplicated: %+v", again)
	}
}

func TestHostSecretRedactionNoticeNamesReferencesByKind(t *testing.T) {
	referenced := []api.Message{{Role: api.MessageRoleTool, HostSecretRedaction: redactedSpan(api.RedactionKindManagedReference)}}
	got := AppendHostSecretRedactionNotice(referenced)
	if len(got) != 2 || got[1].Content != HostSecretRedactionNotice(false, true) {
		t.Fatalf("reference-only notice = %+v", got)
	}

	definitions := appendHostSecretRedactionNotice([]api.Message{{Role: api.MessageRoleUser}}, secretReplacements{references: 1})
	if len(definitions) != 2 || definitions[1].Content != HostSecretRedactionNotice(false, true) {
		t.Fatalf("tool-definition reference was not announced: %+v", definitions)
	}

	if HostSecretRedactionNotice(false, false) != "" {
		t.Fatal("a notice was written with nothing replaced")
	}
	for _, variant := range []string{HostSecretRedactionNotice(false, true), HostSecretRedactionNotice(true, true)} {
		if variant == HostSecretRedactionNotice(true, false) {
			t.Fatal("a notice naming references reads the same as one naming only redactions")
		}
	}
}

// An earlier projection announces what it saw; a later screen that writes a
// reference restates that one notice rather than adding a second.
func TestHostSecretRedactionNoticeIsRestatedInPlace(t *testing.T) {
	announced := AppendHostSecretRedactionNotice([]api.Message{{
		Role: api.MessageRoleTool, HostSecretRedaction: redactedSpan(api.RedactionKindSecret),
	}})
	later := append(append([]api.Message(nil), announced...), api.Message{
		Role: api.MessageRoleTool, HostSecretRedaction: redactedSpan(api.RedactionKindManagedReference),
	})

	got := AppendHostSecretRedactionNotice(later)

	if len(got) != 3 || got[1].Kind != api.MessageKindHostSecretRedactionNotice || got[1].Content != HostSecretRedactionNotice(true, true) {
		t.Fatalf("restated notice = %+v", got)
	}
	if later[1].Content != HostSecretRedactionNotice(true, false) {
		t.Fatal("restating the notice mutated the caller's messages")
	}
}

func TestRepeatedModelRequestUsesCurrentManagedEvidence(t *testing.T) {
	const value = "latency-fixture-protected-value"
	const reference = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a151}}"
	req := modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: value}},
		Tools: []tools.ToolMeta{{Name: "fixture", Description: value,
			ArgsSchema: map[string]any{"type": "object", "description": value}}},
		Debug: modelcall.RequestDebug{ProjectID: "project", RootSessionID: "root", SessionID: "session"},
	}
	before, err := json.Marshal(req)
	testutil.FailErr(t, "encode original request", err)
	var current []secretmatch.Remembered
	screen := NewModelSecretScreen(modelScreenMatcher(t), func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		t.Error("a non-disclosable managed value reached approval")
		return secretmatch.Resolution{Decision: secretmatch.Withhold}, nil
	})
	screen.SetManagedSecretEvidence(func(_ context.Context, project, root string) ([]secretmatch.Remembered, error) {
		if project != "project" || root != "root" {
			t.Errorf("evidence attribution = %q/%q", project, root)
		}
		return current, nil
	})
	for _, phase := range []struct {
		name, reference string
		protected       bool
	}{
		{name: "before protection"},
		{name: "new managed value", reference: reference, protected: true},
		{name: "retired reference", protected: true},
		{name: "restored reference", reference: reference, protected: true},
	} {
		t.Run(phase.name, func(t *testing.T) {
			if phase.protected {
				current = []secretmatch.Remembered{{Secret: value, RuleID: secretmatch.ManagedRuleID,
					Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch,
					NonDisclosable: true, Reference: phase.reference}}
			}
			got, err := screen.Screen(t.Context(), ScreenDestination{ID: "provider", Trusted: true}, req)
			testutil.FailErr(t, "screen repeated request", err)
			wire, err := json.Marshal(got)
			testutil.FailErr(t, "encode screened request", err)
			if strings.Contains(string(wire), value) == phase.protected {
				t.Fatalf("protected=%v, request retained value=%v", phase.protected, strings.Contains(string(wire), value))
			}
			if strings.Contains(string(wire), reference) != (phase.reference != "") {
				t.Fatal("request did not reflect current reference lifecycle")
			}
			after, err := json.Marshal(req)
			testutil.FailErr(t, "encode source request after screening", err)
			if string(after) != string(before) {
				t.Fatal("screening changed the source request")
			}
		})
	}
}

func TestRepeatedModelRequestDoesNotReuseDisclosureDecision(t *testing.T) {
	var destinations []string
	decision := secretmatch.SendUnchanged
	screen := NewModelSecretScreen(modelScreenMatcher(t), func(_ context.Context, alert secretmatch.Alert) (secretmatch.Resolution, error) {
		destinations = append(destinations, alert.DestinationID)
		return secretmatch.Resolution{Decision: decision}, nil
	})
	req := modelSecretRequest()
	got, err := screen.Screen(t.Context(), ScreenDestination{ID: "first"}, req)
	testutil.FailErr(t, "first approved disclosure", err)
	if !strings.Contains(got.Messages[0].Content, modelScreenGitHubToken) {
		t.Fatal("approved send lost its value")
	}
	decision = secretmatch.Withhold
	got, err = screen.Screen(t.Context(), ScreenDestination{ID: "second"}, req)
	if !errors.Is(err, ErrModelRequestSecretWithheld) || len(got.Messages) != 0 {
		t.Fatalf("repeated request escaped refusal: messages=%d error=%v", len(got.Messages), err)
	}
	if len(destinations) != 2 || destinations[0] != "first" || destinations[1] != "second" {
		t.Fatalf("disclosure destinations = %v", destinations)
	}
}

// Every string of a message, its tool calls included, carries one secret.
func secretFilledMessage() api.Message {
	var msg api.Message
	testutil.FillFields(&msg, modelScreenGitHubToken)
	return msg
}

func TestStorageRedactionScreensEveryMessageField(t *testing.T) {
	out, written := redactMessageFields(t.Context(), modelScreenMatcher(t), secretFilledMessage(), nil)
	if left := testutil.FindText(out, modelScreenGitHubToken); len(left) > 0 || written == 0 {
		t.Fatalf("storage copy kept the secret at %v", left)
	}
}

func TestModelRequestRedactionScreensEveryMessageField(t *testing.T) {
	req := modelcall.CompletionRequest{Messages: []api.Message{secretFilledMessage()}}
	out := redactModelRequest(t.Context(), modelScreenMatcher(t), req, nil)
	if left := testutil.FindText(out.Messages, modelScreenGitHubToken); len(left) > 0 {
		t.Fatalf("request copy kept the secret at %v", left)
	}
}

// identifierShapes lists every identifier shape that reaches message fields:
// host UUIDs as generated, host tool-call IDs, provider tool-call tokens in the
// shapes adapter fixtures record, every declared value of every string enum
// reachable from api.Message, and ordinal renderings.
func identifierShapes(t *testing.T) []string {
	t.Helper()
	random := rand.New(rand.NewPCG(7, 11))
	wireToken := func(prefix string, n int) string {
		const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
		b := []byte(prefix)
		for range n {
			b = append(b, alphabet[random.IntN(len(alphabet))])
		}
		return string(b)
	}
	var shapes []string
	for range 64 {
		shapes = append(shapes, uuid.NewString(), uuid.Must(uuid.NewV7()).String(), providerwire.NewToolCallID(),
			wireToken("toolu_01", 22), wireToken("tooluse_", 22), wireToken("call_", 24))
	}
	for _, n := range []int64{0, 1, 7, 42, 1 << 20, 1 << 40, math.MaxInt64} {
		shapes = append(shapes, strconv.FormatInt(n, 10))
	}
	for _, values := range messageEnumValues(t) {
		shapes = append(shapes, values...)
	}
	return shapes
}

// messageEnumValues returns the declared constants of every named string type
// reachable from api.Message, read from the pkg/api declarations.
func messageEnumValues(t *testing.T) map[string][]string {
	t.Helper()
	types := map[string]bool{}
	var walk func(reflect.Type, map[reflect.Type]bool)
	walk = func(rt reflect.Type, open map[reflect.Type]bool) {
		switch rt.Kind() {
		case reflect.String:
			if rt.Name() != "string" && rt.PkgPath() == reflect.TypeFor[api.Message]().PkgPath() {
				types[rt.Name()] = true
			}
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(rt.Elem(), open)
		case reflect.Map:
			walk(rt.Key(), open)
			walk(rt.Elem(), open)
		case reflect.Struct:
			if open[rt] {
				return
			}
			open[rt] = true
			for i := range rt.NumField() {
				walk(rt.Field(i).Type, open)
			}
			delete(open, rt)
		default:
			// Other kinds declare no string constants and contain no types.
		}
	}
	walk(reflect.TypeFor[api.Message](), map[reflect.Type]bool{})
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join("..", "..", "pkg", "api", "*.go"))
	testutil.FailErr(t, "list pkg/api sources", err)
	values := map[string][]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		testutil.FailErr(t, "parse "+path, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				name, ok := value.Type.(*ast.Ident)
				if !ok || !types[name.Name] {
					continue
				}
				for _, expr := range value.Values {
					if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						text, err := strconv.Unquote(lit.Value)
						testutil.FailErr(t, "unquote "+lit.Value, err)
						values[name.Name] = append(values[name.Name], text)
					}
				}
			}
		}
	}
	for name := range types {
		if len(values[name]) == 0 {
			t.Errorf("%s declares no values to screen", name)
		}
	}
	return values
}

// No catalog rule matches an identifier, so redaction never rewrites a row,
// call or enum identity.
func TestRedactionLeavesEveryIdentifierShapeIntact(t *testing.T) {
	matcher := modelScreenMatcher(t)
	for _, shape := range identifierShapes(t) {
		var msg api.Message
		testutil.FillFields(&msg, shape)
		msg.HostSecretRedaction = nil
		stored, written := redactMessageFields(t.Context(), matcher, msg, nil)
		req := modelcall.CompletionRequest{Messages: []api.Message{msg}}
		sent := redactModelRequest(t.Context(), matcher, req, nil)
		hits := inspectModelRequest(t.Context(), matcher, req)
		if written > 0 || len(hits) > 0 || !reflect.DeepEqual(stored, msg) || len(sent.Messages) != 1 || !reflect.DeepEqual(sent.Messages[0], msg) {
			rules := make([]string, 0, len(hits))
			for _, hit := range hits {
				rules = append(rules, hit.match.RuleID)
			}
			t.Errorf("identifier %q was screened as a secret (rules %v)", shape, rules)
		}
	}
}

// The host's own locations reach the model and the store whole, whatever their file
// is called, and a credential beside one is still removed.
func TestSecretScreensKeepHostLocations(t *testing.T) {
	matcher := modelScreenMatcher(t)
	screen := NewModelSecretScreen(matcher, func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	for _, path := range []string{"conf/app_secrets.yml", "api_token.go", "deploy/password", "keys/private_key.pem", ".env.credentials"} {
		cited := citationmd.Citation{Path: path, Line: 3, EndLine: 14}.Token()
		for _, location := range []string{"[read#1 " + cited + "]", "[" + cited + "]", citationmd.FileLink(path, 3, 14)} {
			for _, tc := range []struct{ text, secret string }{
				{text: location},
				{text: location + " " + modelScreenGitHubToken, secret: modelScreenGitHubToken},
				{text: "token: " + modelScreenGitHubToken + "\n" + location, secret: modelScreenGitHubToken},
			} {
				request := modelSecretRequest()
				request.Messages = []api.Message{{Role: api.MessageRoleAssistant, Content: tc.text}}
				sent, err := screen.Screen(t.Context(), ScreenDestination{ID: "provider"}, request)
				testutil.FailErr(t, "screen request", err)
				stored, _ := RedactMessageForStorage(t.Context(), matcher, api.Message{Role: api.MessageRoleAssistant, Content: tc.text})
				// What the model was shown and may send back is kept as it stands.
				if again, _ := RedactMessageForStorage(t.Context(), matcher, sent.Messages[0]); again.Content != stored.Content {
					t.Errorf("%q is kept as %q, and sent back as %q", tc.text, stored.Content, again.Content)
				}
				for name, got := range map[string]string{"sent": sent.Messages[0].Content, "stored": stored.Content} {
					if !strings.Contains(got, location) || (tc.secret != "" && strings.Contains(got, tc.secret)) {
						t.Errorf("%s: %q became %q", name, tc.text, got)
					}
				}
			}
		}
	}
}
