package migrations_test

import (
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	_ "modernc.org/sqlite"
)

func TestEffectPermitMigrationPreservesDeclaredAuthorityVocabulary(t *testing.T) {
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "fixture"}}, Scope: hitl.ActionScope{SessionID: "fixture-session", ProjectID: "fixture-project", ProjectDir: "/fixture"}}
	once := hitl.CurrentActionOption()
	grant := hitl.ApprovalGrant{ID: "fixture-grant", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "fixture-session", Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryActionSet, Pattern: "fixture"}, Title: hitl.TitleAllowForThisChat, Coverage: "fixture action", ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "the action changes"}
	offer := hitl.ApprovalGrantOffer{ID: grant.ID, Rung: hitl.ApprovalRungChat, Scope: grant.Scope, Title: grant.Title, Coverage: grant.Coverage, ExpiresWhen: grant.ExpiresWhen, ReaskWhen: grant.ReaskWhen, Grant: grant}
	trustGrant := hitl.ApprovalGrant{ID: "fixture-trust", Scope: hitl.ApprovalGrantScopeDevice, Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryTrustDestination, Pattern: "fixture-destination"}, Title: "Trust destination", Coverage: "fixture destination", ExpiresWhen: "when revoked", ReaskWhen: "the destination changes"}
	trustOpt := hitl.GrantOption(hitl.ApprovalGrantOffer{
		ID: trustGrant.ID, Rung: hitl.ApprovalRungDevice, Scope: hitl.ApprovalGrantScopeDevice,
		Title: trustGrant.Title, Coverage: trustGrant.Coverage, ExpiresWhen: trustGrant.ExpiresWhen, ReaskWhen: trustGrant.ReaskWhen,
		Grant: trustGrant,
		Authority: []hitl.ApprovalAuthorityDelta{
			{Kind: hitl.AuthorityCurrentAction},
			{Kind: hitl.AuthorityTrustDestination, Grant: &trustGrant, TrustDestination: &hitl.TrustDestinationDelta{ProviderID: "fixture-provider", DestinationID: "fixture-destination", Label: "Fixture"}},
		},
	})
	pathGrant := hitl.ApprovalGrant{
		ID: "fixture-path", Scope: hitl.ApprovalGrantScopeChat, ChatSessionID: "fixture-session",
		Predicate: hitl.ApprovalGrantPredicate{Category: hitl.ApprovalGrantCategoryPath, Pattern: "/fixture/data", Path: &pathgrant.Path{Path: "/fixture/data", Access: pathgrant.AccessWrite, Tree: true}},
		Title:     hitl.TitleAllowForThisChat, Coverage: "/fixture/data", ExpiresWhen: hitl.ExpiresWhenChatDeleted, ReaskWhen: "a different path",
	}
	pathOpt := hitl.GrantOption(hitl.ApprovalGrantOffer{
		ID: pathGrant.ID, Rung: hitl.ApprovalRungChat, Scope: pathGrant.Scope,
		Title: pathGrant.Title, Coverage: pathGrant.Coverage, ExpiresWhen: pathGrant.ExpiresWhen, ReaskWhen: pathGrant.ReaskWhen,
		Grant: pathGrant,
	})
	quietDecision := &gate.Decision{Primary: api.GateAuthorityMisuse, ReasonKey: "authority_misuse:fixture/command", Cited: []gate.Fact{{Gate: api.GateAuthorityMisuse, Key: "detection.rule", Value: "fixture", Source: "detection_pack"}}}
	quietOptions := append([]hitl.ApprovalOption{once}, hitl.QuietOptions(action, quietDecision, nil, nil)...)
	covered := map[hitl.AuthorityDeltaKind]bool{}
	for _, fixture := range []struct {
		name     string
		subject  hitl.ApprovalSubjectKind
		options  []hitl.ApprovalOption
		decision *gate.Decision
	}{
		{"current action", hitl.ApprovalSubjectAction, []hitl.ApprovalOption{once}, nil},
		{"grant", hitl.ApprovalSubjectAction, []hitl.ApprovalOption{once, hitl.GrantOption(offer)}, nil},
		{"day grant", hitl.ApprovalSubjectAction, []hitl.ApprovalOption{once, hitl.GrantOption(hitl.DayRung(offer))}, nil},
		{"path grant", hitl.ApprovalSubjectPathAccess, []hitl.ApprovalOption{pathOpt}, nil},
		{"trust destination", hitl.ApprovalSubjectDestinationSet, []hitl.ApprovalOption{trustOpt}, nil},
		{"quiet", hitl.ApprovalSubjectAction, quietOptions, quietDecision},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			decision := fixture.decision
			if decision == nil {
				_, decision = gate.Evaluate(gate.Facts{Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest, ApprovalRequest: &gate.ApprovalRequest{Count: 1}}, gate.DefaultPosture)
			}
			primary, cited, reasons := hitl.PresentDecision(decision)
			stage := hitl.ApprovalStagePreSpawn
			if fixture.subject == hitl.ApprovalSubjectDestinationSet {
				stage = hitl.ApprovalStagePreDial
			}
			var pathSubjects []hitl.ApprovalPathSubject
			if fixture.subject == hitl.ApprovalSubjectPathAccess {
				pathSubjects = []hitl.ApprovalPathSubject{{Path: pathGrant.Predicate.Path.Path, Access: pathGrant.Predicate.Path.Access, Folder: true}}
			}
			plan, err := hitl.NewApprovalPlanWithPathSubjects(action, stage, hitl.ApprovalSubject{Kind: fixture.subject, Title: "Fixture action", Targets: []hitl.ApprovalTarget{{Kind: "fixture", Label: "fixture"}}}, hitl.ApprovalPresentation{Action: "Use fixture", Impact: "Use fixture authority", Gate: primary, Cited: cited}, reasons, fixture.options, pathSubjects, hitl.FaceContext{})
			testutil.FailErr(t, "prepare actual owner plan", err)
			testutil.FailErr(t, "validate original owner plan", plan.Validate())
			for _, option := range plan.Options {
				for _, delta := range option.Authority {
					covered[delta.Kind] = true
				}
			}
			assertRetainedAuthorityKindsPlan(t, plan)
		})
	}
	requireAuthorityVocabularyCoverage(t, covered)
}

func assertRetainedAuthorityKindsPlan(t *testing.T, plan *hitl.ApprovalPlan) {
	t.Helper()
	original, err := json.Marshal(plan)
	testutil.FailErr(t, "encode original owner plan", err)
	payload, err := json.Marshal(map[string]any{"approval_plan": plan})
	testutil.FailErr(t, "encode checkpoint", err)
	database, err := sql.Open("sqlite", t.TempDir()+"/fixture.db")
	testutil.FailErr(t, "open isolated checkpoint", err)
	defer database.Close()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin format conversion", err)
	_, err = tx.Exec(`
CREATE TABLE sessions (id TEXT PRIMARY KEY) STRICT;
CREATE TABLE checkpoints(id TEXT PRIMARY KEY, kind TEXT NOT NULL, payload_json TEXT, authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT '') STRICT;
CREATE TABLE approval_operations(checkpoint_id TEXT PRIMARY KEY, option_json TEXT NOT NULL, authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT '') STRICT;
CREATE TABLE chat_grants(chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, id TEXT NOT NULL, checkpoint_id TEXT NOT NULL, delta_json TEXT NOT NULL, created_at TEXT NOT NULL, expires_at TEXT, authority_format TEXT NOT NULL DEFAULT '', authority_digest TEXT NOT NULL DEFAULT '', authority_body TEXT NOT NULL DEFAULT '', PRIMARY KEY(chat_session_id, id)) STRICT, WITHOUT ROWID;`)
	testutil.FailErr(t, "create tables", err)
	_, err = tx.Exec(`INSERT INTO checkpoints (id, kind, payload_json) VALUES ('fixture', 'tool_approval', ?)`, string(payload))
	testutil.FailErr(t, "persist actual owner plan", err)
	step := migrations.AuthorityKinds()
	testutil.FailErr(t, "apply authority-kinds migration", step.Apply(t.Context(), tx))
	testutil.FailErr(t, "commit fixture conversion", tx.Commit())
	var raw, format, digest, body string
	testutil.FailErr(t, "read migrated checkpoint", database.QueryRow(`SELECT payload_json,authority_format,authority_digest,authority_body FROM checkpoints WHERE id='fixture'`).Scan(&raw, &format, &digest, &body))
	var restored struct {
		Plan hitl.ApprovalPlan `json:"approval_plan"`
	}
	testutil.FailErr(t, "read canonical owner shape", json.Unmarshal([]byte(raw), &restored))
	testutil.FailErr(t, "validate retained owner identity", restored.Plan.Validate())
	encoded, err := json.Marshal(restored.Plan)
	testutil.FailErr(t, "encode canonical restored plan", err)
	if string(original) != string(encoded) || format != "" || digest != "" || body != "" {
		t.Fatal("migration changed the canonical plan or minted native authority")
	}
	if raw != string(payload) {
		t.Fatal("migration rewrote an already-canonical authority payload")
	}
}
