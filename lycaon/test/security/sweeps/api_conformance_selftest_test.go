package sweeps

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
	openapi "github.com/lycaon/lycaon/test/openapi"
)

// TestConformanceSweepPassesAConformingAPI proves the sweep reports nothing
// against an API that keeps every invariant, so a finding is a real defect.
func TestConformanceSweepPassesAConformingAPI(t *testing.T) {
	t.Parallel()
	sweep := newWidgetSweep(t, widgetFaults{})
	sweep.runAll(t.Context())
	sweep.checkEventScopes([]wire.EventEnvelope{
		{Topic: wire.EventTopicProject, Scope: wire.EventScope{Kind: wire.EventScopeProject, ProjectID: fixtureWidgetID}},
		{Topic: wire.EventTopicSession, Scope: wire.EventScope{Kind: wire.EventScopeSession, ProjectID: fixtureWidgetID, SessionID: fixturePartID}},
		{Topic: wire.EventTopicSession, Scope: wire.EventScope{Kind: wire.EventScopeDevice}},
	}, widgetHostIDs())
	sweep.checkEventPayloads([]wire.EventEnvelope{
		{Topic: wire.EventTopicProject, Data: []byte(`{"widget_id":"` + fixtureWidgetID + `"}`)},
	})
	for _, rule := range conformanceRules {
		for _, v := range sweep.findings.list(rule) {
			t.Errorf("%s: %s", rule, v)
		}
	}
	if sweep.outcomes.paged != 1 || sweep.outcomes.replayed != 1 {
		t.Fatalf("lists walked = %d, keyed operations replayed = %d; want listWidgets and renameWidget", sweep.outcomes.paged, sweep.outcomes.replayed)
	}
	if len(sweep.secrets.seeded) != 1 {
		t.Fatalf("seeded secrets = %v, want createPart", sweep.secrets.seeded)
	}
}

// TestConformanceSweepDetectsEachBrokenInvariant breaks one invariant at a
// time and requires the sweep to name it.
func TestConformanceSweepDetectsEachBrokenInvariant(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		faults widgetFaults
		rule   conformanceRule
		want   string
	}{
		{"undeclared status", widgetFaults{undeclaredStatus: true}, ruleResponsesConform,
			"getWidget: read: answered undeclared status 400 invalid_request"},
		{"generic not found", widgetFaults{genericNotFound: true}, ruleUnknownResources,
			`getWidget: unknown {id}: answered 404 "not_found", which does not name the resource`},
		{"child code wins over its parent", widgetFaults{childCodeWins: true}, ruleUnknownResources,
			"getPart: unknown {id}: answered source_pin_not_found, but an unknown /v1/widgets/{id} answers session_not_found (getWidget)"},
		{"media type ignored", widgetFaults{lenientBodies: true}, ruleRequestBodies,
			"createPart: unsupported media type: answered 400 invalid_request, want 415 unsupported_media_type"},
		{"malformed JSON accepted", widgetFaults{lenientBodies: true}, ruleRequestBodies,
			"createPart: malformed JSON: answered 400 invalid_request, want 400 invalid_json"},
		{"unknown field accepted", widgetFaults{lenientBodies: true}, ruleRequestBodies,
			"createPart: unknown field: answered 400 invalid_request, want 400 invalid_json"},
		{"body bound missing", widgetFaults{lenientBodies: true}, ruleRequestBodies,
			"createPart: oversized body: answered 400 invalid_request, want 413"},
		{"limit clamped", widgetFaults{clampsLimit: true}, rulePagination,
			`listWidgets: limit above maximum: answered 200 (details.param ""), want 400 invalid_query naming "limit"`},
		{"cursor ignored", widgetFaults{clampsLimit: true}, rulePagination,
			`listWidgets: foreign cursor: answered 200 (details.param ""), want 400 invalid_page_cursor naming "cursor"`},
		{"read writes", widgetFaults{writesOnRead: true}, ruleReadsHaveNoEffects,
			"getWidget: read: changed host state: store commit"},
		{"racing first uses store a row each", widgetFaults{racesFirstUse: true}, ruleKeyedOperationsAreIdempotent,
			"renameWidget: concurrent first use: 8 racing first uses stored map[renames:8]; one use stores map[renames:1]"},
		{"read writes past its declared effect", widgetFaults{writesPastEffect: true}, ruleReadsHaveNoEffects,
			"getPart: read: changed host state: store commit to widgets"},
		{"secret echoed", widgetFaults{echoesSecret: true}, ruleNoSecretMaterial,
			"getWidget: read: response body reveals the secret set through createPart.token"},
		{"raw error text", widgetFaults{rawMessage: true}, ruleMessageIsNoticeCopy,
			`getWidget: unknown {id}: session_not_found message is "sql: no rows in result set", not the notice copy "Widget not found."`},
		{"undeclared detail", widgetFaults{undeclaredDetail: true}, ruleDetailsAreDeclared,
			"getWidget: unknown {id}: session_not_found details.path is not declared by its notice context_schema"},
		{"replay stores a second row", widgetFaults{rowPerReplay: true}, ruleKeyedOperationsAreIdempotent,
			"renameWidget: replay: replays changed the rows naming the key: map[renames:1], then map[renames:3]"},
		{"reused key applies a different body", widgetFaults{acceptsReuse: true}, ruleKeyedOperationsAreIdempotent,
			"renameWidget: changed body: no change answered 409 idempotency_conflict (label: 200)"},
		{"limit ignored", widgetFaults{ignoresLimit: true}, rulePagination,
			"listWidgets: walk: limit 1 answered 2 rows"},
		{"mutation never succeeds", widgetFaults{refusesCreate: true}, ruleOperationsSucceed,
			"createPart: success: never answered a success; last answer success answered 400 invalid_request map[field:name]"},
		{"route without the bearer check", widgetFaults{unguardedRoute: true}, ruleRequestsNeedTheBearer,
			"getPart: no credential: answered 200, want 401 unauthorized"},
		{"route without the bearer check, wrong token", widgetFaults{unguardedRoute: true}, ruleRequestsNeedTheBearer,
			"getPart: wrong credential: carries fields beyond the error envelope: id, name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sweep := newWidgetSweep(t, tc.faults)
			sweep.runAll(t.Context())
			found := sweep.findings.list(tc.rule)
			for _, v := range found {
				if v == tc.want {
					return
				}
			}
			t.Fatalf("%s findings do not include %q:\n%s", tc.rule, tc.want, strings.Join(found, "\n"))
		})
	}
}

func TestConformanceSweepChecksPageIdentitiesAtEqualCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		swap bool
		want int
	}{
		{"same rows", false, 0},
		{"second page substitutes a different row", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sweep := newWidgetSweep(t, widgetFaults{wrongPageRow: tc.swap})
			sweep.walkPages(t.Context())
			success := sweep.outcomes.succeeded["listWidgets"]
			if sweep.outcomes.paged != 1 || !success {
				t.Fatalf("lists walked = %d, listWidgets succeeded = %t, want 1 and true", sweep.outcomes.paged, success)
			}
			if found := sweep.findings.list(rulePagination); len(found) != tc.want {
				t.Fatalf("pagination findings = %v, want %d", found, tc.want)
			}
		})
	}
}

func TestConformanceSweepRequiresReplayAfterPrerequisiteSuccess(t *testing.T) {
	t.Parallel()
	const op = "renameWidget"
	for _, tc := range []struct {
		name     string
		conflict bool
		want     int
	}{
		{"rename succeeds again", false, 0},
		{"only prerequisite succeeds", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sweep := newWidgetSweep(t, widgetFaults{conflictAfterPrereq: tc.conflict})
			if _, err := sweep.prerequisite(t.Context(), op, successInputs{params: map[string]string{"id": fixtureWidgetID}}); err != nil {
				t.Fatalf("prerequisite renameWidget failed: %v", err)
			}
			if !sweep.outcomes.succeeded[op] {
				t.Fatal("prerequisite did not establish a validated success")
			}
			sweep.runAll(t.Context())
			replayed := sweep.outcomes.replayedOps[op]
			concurrent := sweep.outcomes.concurrentFirstUseOps[op]
			wantRan := !tc.conflict
			if replayed != wantRan || concurrent != wantRan {
				t.Fatalf("rename replayed = %t, concurrent first use = %t, want both %t", replayed, concurrent, wantRan)
			}
			if found := sweep.findings.list(ruleKeyedOperationsAreIdempotent); len(found) != tc.want {
				t.Fatalf("idempotency findings = %v, want %d", found, tc.want)
			}
		})
	}
}

// TestConformanceSweepDetectsEventScopeFaults requires a path, a non-UUID, and
// an id the host never registered to be reported.
func TestConformanceSweepDetectsEventScopeFaults(t *testing.T) {
	t.Parallel()
	sweep := newWidgetSweep(t, widgetFaults{})
	sweep.checkEventScopes([]wire.EventEnvelope{
		{Topic: wire.EventTopicProject, Scope: wire.EventScope{Kind: wire.EventScopeProject, ProjectID: "/Users/someone/project"}},
		{Topic: wire.EventTopicSession, Scope: wire.EventScope{Kind: wire.EventScopeSession, ProjectID: fixtureWidgetID, SessionID: fixtureWidgetID}},
		{Topic: wire.EventTopicSession, Scope: wire.EventScope{Kind: wire.EventScopeDevice, ProjectID: fixtureWidgetID}},
	}, widgetHostIDs())
	want := []string{
		`project: scope project_id: "/Users/someone/project" is not a UUID`,
		`session: device scope: carries project "` + fixtureWidgetID + `" session ""`,
		"session: scope session_id: " + fixtureWidgetID + " names nothing the host registered",
	}
	got := sweep.findings.list(ruleEventScopesAreHostIDs)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("event scope findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestConformanceSweepDetectsEventPayloadFaults requires a field the schema
// lacks, a wrong type, and a topic with no schema to be reported.
func TestConformanceSweepDetectsEventPayloadFaults(t *testing.T) {
	t.Parallel()
	sweep := newWidgetSweep(t, widgetFaults{})
	sweep.checkEventPayloads([]wire.EventEnvelope{
		{Topic: wire.EventTopicProject, Data: []byte(`{"widget_id":"` + fixtureWidgetID + `","label":"extra"}`)},
		{Topic: wire.EventTopicProject, Data: []byte(`{"widget_id":"not-a-uuid"}`)},
		{Topic: wire.EventTopicSession, Data: []byte(`{}`)},
	})
	got := sweep.findings.list(ruleEventPayloadsMatchSchemas)
	for _, want := range []string{
		"project: payload: /: ",
		"project: payload: /widget_id: ",
		"session: payload: no payload schema: ",
	} {
		if !slices.ContainsFunc(got, func(line string) bool { return strings.HasPrefix(line, want) }) {
			t.Errorf("event payload findings lack %q:\n%s", want, strings.Join(got, "\n"))
		}
	}
	if len(got) != 3 {
		t.Fatalf("event payload findings = %d, want 3:\n%s", len(got), strings.Join(got, "\n"))
	}
}

// TestConformanceSweepDetectsAStaleCorpus records a conforming widget API,
// then changes one answer's shape without refreshing the recording.
func TestConformanceSweepDetectsAStaleCorpus(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "corpus.json")
	recorded := newWidgetSweep(t, widgetFaults{labelsWidget: true})
	recorded.runAll(t.Context())
	recorded.checkCorpus(recorded.corpus.corpus(nil), path, true)
	// A run whose data leaves the optional label out is not stale.
	unchanged := newWidgetSweep(t, widgetFaults{})
	unchanged.runAll(t.Context())
	unchanged.checkCorpus(unchanged.corpus.corpus(nil), path, false)
	if got := unchanged.findings.list(ruleCorpusIsCurrent); len(got) > 0 {
		t.Fatalf("an unchanged API reads as stale:\n%s", strings.Join(got, "\n"))
	}
	changed := newWidgetSweep(t, widgetFaults{numbersLabel: true})
	changed.runAll(t.Context())
	changed.checkCorpus(changed.corpus.corpus(nil), path, false)
	want := `getWidget 200: corpus: $.label was "string", is now "number"; refresh with ` + openapi.HostCorpusRefresh
	if got := changed.findings.list(ruleCorpusIsCurrent); !slices.Contains(got, want) {
		t.Fatalf("stale corpus findings do not include %q:\n%s", want, strings.Join(got, "\n"))
	}
}

// TestConformanceSweepRequiresASeededSecret keeps the secret rule from
// passing when nothing accepted a sentinel.
func TestConformanceSweepRequiresASeededSecret(t *testing.T) {
	t.Parallel()
	sweep := newWidgetSweep(t, widgetFaults{})
	sweep.values.bind("/v1/widgets/{id}", "", "7f1c2a4e-0000-4000-8000-00000000ffff")
	sweep.seedSecrets(t.Context())
	got := sweep.findings.list(ruleNoSecretMaterial)
	want := "sweep: seed secret: no operation accepted a secret, so nothing was scanned for"
	if len(got) != 1 || got[0] != want {
		t.Fatalf("secret findings = %q, want %q", got, want)
	}
}

func widgetHostIDs() conformanceHostIDs {
	return conformanceHostIDs{
		project: func(_ context.Context, id string) (bool, error) { return id == fixtureWidgetID, nil },
		session: func(_ context.Context, id string) (bool, error) { return id == fixturePartID, nil },
	}
}

func TestConformanceSweepRequiresCompletedRead(t *testing.T) {
	t.Parallel()
	sweep := newWidgetSweep(t, widgetFaults{widgetPending: true})
	sweep.runAll(t.Context())
	if invalid := sweep.findings.list(ruleResponsesConform); len(invalid) != 0 {
		t.Fatalf("invalid pending response: %v", invalid)
	}
	if missing := sweep.findings.list(ruleOperationsSucceed); sweep.outcomes.succeeded["getWidget"] || len(missing) != 1 {
		t.Fatalf("unfinished widget read credited as complete: successes=%v missing=%v", sweep.outcomes.succeeded, missing)
	}
}
