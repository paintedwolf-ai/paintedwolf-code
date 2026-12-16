package promptloop_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/hostsyntax/hostsyntaxtest"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/watch"
)

// producedFact is one value a real producer published for an executable
// fact, with the check its consumer's reading must pass.
type producedFact struct {
	label string
	value any
	check func(t *testing.T, consumers factConsumers, text string)
}

// Every executable fact reaches copy only as text its producer encoded, and
// that text reads back through the program that consumes it. A fact declared
// executable without a producer here fails, so a new one cannot skip the check.
func TestEveryExecutableFactRoundTripsThroughItsConsumer(t *testing.T) {
	ctx := t.Context()
	consumers := newFactConsumers(t)
	produced := map[string][]producedFact{}
	add := func(fact string, p producedFact) { produced[fact] = append(produced[fact], p) }

	for _, fixture := range recoveryFactRequests() {
		facts := assembleRecoveryFacts(t, fixture.request)
		for fact := range oarcopy.ExecutableFacts() {
			value, ok := facts[fact]
			if !ok || isEmptyFact(value) {
				continue
			}
			add(fact, producedFact{label: fixture.name, value: value, check: admittedOn(ctx, fixture.request)})
		}
	}

	for _, area := range []string{"output", "scratch"} {
		for _, name := range hostsyntaxtest.HostileNames() {
			address := "@" + area + "/" + name
			vars := promptloop.SpillHintVars(tooloutput.WireSpillOutcome{}, &outputviews.View{OutputPath: address}, "")
			want := "/session/" + area + "/" + name
			add("shell_output_path", producedFact{label: address, value: vars["shell_output_path"], check: shellExpandsTo(want)})
			add("python_output_path", producedFact{label: address, value: vars["python_output_path"], check: pythonEvaluatesTo(want)})
		}
	}

	for _, name := range hostsyntaxtest.HostileNames() {
		value := promptloop.CanonicalRecallRetirementCall("scan.findings", map[string]any{"path": name})
		add("tool_recall_call", producedFact{label: name, value: value, check: recallContinuationFor("scan.findings")})
	}

	for _, name := range hostsyntaxtest.HostileNames() {
		if !utf8.ValidString(name) {
			continue // tool arguments travel as JSON text, which holds only valid UTF-8
		}
		add("evidence_recall_call", producedFact{label: name, value: promptloop.EvidenceRecallCall(name),
			check: callReadsBack("recall", map[string]any{"query": "handle:" + name}, false)})
		add("overlay_preview_call", producedFact{label: name, value: promptloop.OverlayPreviewCall(name),
			check: callReadsBack("preview_overlay", map[string]any{"overlay_id": name}, true)})
		add("watch_inspect_call", producedFact{label: name, value: watch.InspectCall(name),
			check: callReadsBack("watch_control", map[string]any{"handle": name, "operation": "inspect"}, false)})
	}

	for fact, grammar := range oarcopy.ExecutableFacts() {
		if len(produced[fact]) == 0 {
			t.Errorf("executable fact %s (%s) has no producer fixture", fact, grammar)
			continue
		}
		for _, p := range produced[fact] {
			published, ok := oarcopy.FactsFromData(map[string]any{fact: p.value})[oarcopy.HostFactNamespace+"."+fact]
			if !ok || published == nil {
				t.Errorf("%s (%s): producer value %T was refused", fact, p.label, p.value)
				continue
			}
			texts, isList := published.([]string)
			if !isList {
				texts = []string{published.(string)}
			}
			for _, text := range texts {
				p.check(t, consumers, text)
			}
		}
		// A plain string in the same slot never reaches copy.
		if got := oarcopy.FactsFromData(map[string]any{fact: "text"})[oarcopy.HostFactNamespace+"."+fact]; got != nil {
			t.Errorf("%s published plain text %q", fact, got)
		}
	}
}

type recoveryFixture struct {
	name    string
	request toolreach.Request
}

func recoveryFactRequests() []recoveryFixture {
	programs := map[string]map[string]bool{
		"sed": {"stream-script": true, "-i": true}, "awk": {"always": true}, "unzip": {"listing-or-stream-decode": true},
		"tar": {"listing-or-stream-decode": true, "create-extract-compress-decompress-to-path": true}, "patch": {"dry-run": true, "mutation": true}, "yq": {"stream": true, "-i": true},
		"head": {"always": true}, "tee": {"each-target": true}, "grep": {"always": true}, "cat": {"always": true},
	}
	names := map[string]bool{}
	for name := range programs {
		names[name] = true
	}
	commandSchema := map[string]map[string]any{"command": {"properties": map[string]any{"command": map[string]any{"type": "string"}}}}
	return []recoveryFixture{
		{"command callable", toolreach.Offered([]string{"command"}).
			WithProgramTable(toolreach.NewProgramTable(names, programs)).WithSchemas(commandSchema)},
		{"command loadable", toolreach.Freeze([]string{"request_tools", "read"}, toolsurface.Compile([]string{"request_tools", "read"}, []string{"command"})).
			WithPrograms(func(string) bool { return true }).
			WithSchemas(map[string]map[string]any{"read": {"properties": map[string]any{"path": map[string]any{"type": "string"}}}})},
	}
}

func assembleRecoveryFacts(t *testing.T, request toolreach.Request) map[string]any {
	t.Helper()
	gc := oar.NewGuardContext()
	tools.RegisterRecoveryFacts(toolreach.WithRequest(t.Context(), request), gc)
	for fact := range oarcopy.ExecutableFacts() {
		testutil.FailErr(t, "resolve "+fact, gc.Ensure(oarcopy.HostFactNamespace+"."+fact))
	}
	return gc.ObservationData
}

func isEmptyFact(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case hostsyntax.Value:
		return hostsyntax.IsZero(v)
	case []hostsyntax.Shell:
		return len(v) == 0
	}
	return false
}

// admittedOn checks that a command reads back as words the request admits,
// and that a tool call parses to a call the request can reach.
func admittedOn(ctx context.Context, request toolreach.Request) func(*testing.T, factConsumers, string) {
	return func(t *testing.T, consumers factConsumers, text string) {
		t.Helper()
		if strings.HasPrefix(text, "`") {
			call, ok := consumers.parseCall(text)
			if !ok {
				t.Errorf("call %s does not parse as one call", text)
				return
			}
			if _, ok := request.Sequence(ctx, call); !ok {
				t.Errorf("call %s parsed to %+v, which the request cannot reach", text, call)
			}
			return
		}
		words := consumers.shellWords(t, text)
		if !request.ProgramInvocation(ctx, words...) {
			t.Errorf("command %s reads back as %q, which the request does not admit", text, words)
		}
	}
}

// callReadsBack checks that a tool call parses to exactly tool with args.
func callReadsBack(tool string, args map[string]any, partial bool) func(*testing.T, factConsumers, string) {
	return func(t *testing.T, consumers factConsumers, text string) {
		t.Helper()
		call, ok := consumers.parseCall(text)
		if !ok {
			t.Errorf("call %s does not parse as one call", text)
			return
		}
		if call.Tool != tool || call.Partial != partial || !reflect.DeepEqual(call.Args, args) {
			t.Errorf("call %s parsed to %s(%#v) partial=%t, want %s(%#v) partial=%t", text, call.Tool, call.Args, call.Partial, tool, args, partial)
		}
	}
}

func shellExpandsTo(want string) func(*testing.T, factConsumers, string) {
	return func(t *testing.T, consumers factConsumers, text string) {
		t.Helper()
		if got := consumers.shellWords(t, text); len(got) != 1 || got[0] != want {
			t.Errorf("shell path %s expanded to %q, want %q", text, got, want)
		}
	}
}

func pythonEvaluatesTo(want string) func(*testing.T, factConsumers, string) {
	return func(t *testing.T, consumers factConsumers, text string) {
		t.Helper()
		if got := consumers.pythonBytes(t, text); !bytes.Equal(got, []byte(want)) {
			t.Errorf("python path %s evaluated to %q, want %q", text, got, want)
		}
	}
}

func recallContinuationFor(view string) func(*testing.T, factConsumers, string) {
	return func(t *testing.T, _ factConsumers, text string) {
		t.Helper()
		var continuation recall.RecordContinuation
		if err := json.Unmarshal([]byte(text), &continuation); err != nil {
			t.Errorf("recall continuation %s is not JSON: %v", text, err)
			return
		}
		req := continuation.Record
		if recall.NewStockRecordRegistry().ValidateRequest(req) != nil {
			t.Errorf("recall continuation %s is not a valid record request", text)
		}
		if req.View != view && !(req.View == recall.RecordViewHelp && reflect.DeepEqual(req.Params, map[string]any{"view": view})) {
			t.Errorf("recall continuation %s names neither %s nor its help", text, view)
		}
	}
}

// factConsumers holds the real programs encoded facts are read by.
type factConsumers struct {
	catalog *toolvocab.Catalog
	shell   string
	python  string
}

func newFactConsumers(t *testing.T) factConsumers {
	t.Helper()
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "catalog", err)
	profiles, err := sandbox.LoadToolProfilesWithCatalog(eff)
	testutil.FailErr(t, "profiles", err)
	schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	testutil.FailErr(t, "schemas", err)
	catalog, err := toolvocab.NewCatalog(schemas, profiles, toolvocab.Provenance{})
	testutil.FailErr(t, "vocab catalog", err)
	return factConsumers{catalog: catalog, shell: requireConsumer(t, "sh"), python: requireConsumer(t, "python3")}
}

func requireConsumer(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("native qualification requires %s: %v", name, err)
		}
		t.Skipf("%s is unavailable on this host: %v", name, err)
	}
	return path
}

// parseCall reads one copy-form call. A bare partial call such as `read(…)`
// names its tool with no arguments; its tool may be one only the request
// offers, which the caller checks against the request.
func (c factConsumers) parseCall(text string) (toolreach.Call, bool) {
	if calls := toolvocabtest.ParseCallExamples(c.catalog, text); len(calls) == 1 {
		return toolreach.Call{Tool: calls[0].Tool, Args: calls[0].Args, Partial: calls[0].HasEllipsis}, true
	}
	calls := toolvocab.CallsOf(func(string) bool { return true }, text)
	if len(calls) == 1 && strings.TrimSpace(calls[0].Body) == "\u2026" {
		return toolreach.Call{Tool: calls[0].Tool, Partial: true}, true
	}
	return toolreach.Call{}, false
}

func (c factConsumers) shellWords(t *testing.T, text string) []string {
	t.Helper()
	cmd := exec.Command(c.shell, "-c", `printf '%s\0' `+text)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "output=/session/output", "scratch=/session/scratch"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("shell refused %s: %v", text, err)
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

func (c factConsumers) pythonBytes(t *testing.T, expr string) []byte {
	t.Helper()
	code := fmt.Sprintf("import os, sys\nsys.stdout.write(os.fsencode(%s).hex())\n", expr)
	cmd := exec.Command(c.python, "-I", "-c", code)
	cmd.Env = []string{"output=/session/output", "scratch=/session/scratch"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python refused %s: %v", expr, err)
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("python output for %s: %v", expr, err)
	}
	return raw
}
