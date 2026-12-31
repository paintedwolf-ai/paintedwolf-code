package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/classification"
	"github.com/lycaon/lycaon/test/contract/invariants/errortext"
	"github.com/lycaon/lycaon/test/contract/invariants/failclosed"
	"github.com/lycaon/lycaon/test/contract/invariants/messageclassifier"
	"github.com/lycaon/lycaon/test/contract/invariants/providerboundary"
	"github.com/lycaon/lycaon/test/contract/invariants/renderedsurface"
	"github.com/lycaon/lycaon/test/contract/invariants/untypedboundary"
	"github.com/lycaon/lycaon/test/contract/invariants/vocabtype"
)

func TestTypedBoundaryRules(t *testing.T) {
	t.Parallel()
	const module = "github.com/lycaon/lycaon/"
	renderedTypes := map[string]string{
		"lycaon/pkg/api/message.go": `package api
type MessageOrigin string
const MessageOriginHost MessageOrigin = "host"
const MessageOriginTool MessageOrigin = "tool"
const ContentSourceNotice = "host_notice"
type MessageContentPart struct { Origin MessageOrigin; Source string }
type Message struct { Origin MessageOrigin; Parts []MessageContentPart }
var hostContentSources = map[string]bool{ContentSourceNotice: true}
func HostContentSourceModelVisible() {}
`,
		"lycaon/pkg/requestframe/state.go":        "package requestframe\ntype State struct{ ModelProjected bool }\n",
		"lycaon/internal/llm/transcript/parts.go": "package transcript\nfunc ProjectContentParts() {}\nfunc ProjectFor() {}\n",
	}
	vocabTypes := map[string]string{
		"lycaon/pkg/api/enums.generated.go": `package api
type MessageKind string
const MessageText MessageKind = "text"
const MessageNotice MessageKind = "notice"
type WorkerStatus string
const WorkerIdle WorkerStatus = "idle"
const WorkerBusy WorkerStatus = "busy"
type WorkflowRunStatus string
const RunOpen WorkflowRunStatus = "open"
const RunClosed WorkflowRunStatus = "closed"
`,
		"lycaon/internal/session/promptinput/signal.go": "package promptinput\ntype HostSignal struct{}\n",
	}
	for _, tc := range []struct {
		argumentCase
		family invariants.Family
		key    string
	}{
		{argumentCase{
			"model-and-provider-identity-stays-in-adapters", "internal/session/turn.go",
			"package session\ntype request struct{ ProviderID, Prior string }\nfunc probe(r request) bool { return r.ProviderID == $ }\n",
			`"acme"`, "r.Prior", 3, map[string]string{"lycaon/internal/llm/client.go": "package llm\n"},
		}, providerboundary.Family, "internal/session/turn.go:probe"},
		{argumentCase{
			"adapter-fields-stay-out-of-loop-structs", "internal/llm/providers/acme/models.go",
			"package acme\nimport \"" + module + "internal/coordinator/promptloop\"\nfunc probe() promptloop.Turn { return promptloop.Turn{$: \"large\"} }\n",
			"ModelTier", "Label", 3, map[string]string{
				"lycaon/internal/coordinator/promptloop/loop.go": "package promptloop\ntype Turn struct{ ModelTier, Label string }\nfunc label(t Turn) string { return t.Label }\n",
			},
		}, providerboundary.Family, "internal/llm/providers/acme/models.go:probe"},
		{argumentCase{
			"restrictive-vocabularies-decide-on-effective-values", "internal/policy/decide.go",
			"package policy\nimport \"" + module + "pkg/api\"\nfunc probe(t api.Trust) bool { return $ == api.TrustFull }\n",
			"t", "t.Effective()", 3, map[string]string{
				"docs/openapi/vocab/Trust.yaml": "name: Trust\nrestrictive: none\n",
				"lycaon/pkg/api/trust.go":       "package api\ntype Trust string\nconst TrustNone Trust = \"none\"\nconst TrustFull Trust = \"full\"\nfunc (t Trust) Effective() Trust { return TrustNone }\n",
			},
		}, failclosed.Family, "internal/policy/decide.go:probe"},
		{argumentCase{
			"identity-keys-refuse-empty-parts", "internal/grants/key.go",
			"package grants\nimport \"" + module + "internal/identitykey\"\nfunc probe(session string) (identitykey.Key, bool) { return $ }\n",
			"identitykey.Key(session), true", "identitykey.Of(session)", 3, map[string]string{
				"lycaon/internal/identitykey/key.go": "package identitykey\ntype Key string\nfunc Of(parts ...string) (Key, bool) { return \"\", false }\n",
			},
		}, failclosed.Family, "internal/grants/key.go:probe"},
		{argumentCase{
			"binding-identities-refuse-unknown-providers", "internal/dispatch/bind.go",
			"package dispatch\nimport \"" + module + "internal/tools\"\nfunc probe(m tools.ToolMeta) (id string, known bool) { id, $ = m.BindingIdentity(); return id, known }\n",
			"_", "known", 3, map[string]string{
				"lycaon/internal/tools/meta.go": "package tools\ntype ToolMeta struct{}\nfunc (ToolMeta) BindingIdentity() (string, bool) { return \"\", false }\n",
			},
		}, failclosed.Family, "internal/dispatch/bind.go:probe"},
		{argumentCase{
			"record-readers-can-report-gaps", "internal/coordinationrecords/workers.go",
			"package coordinationrecords\nimport \"" + module + "internal/recordrelations\"\nvar _ recordrelations.Incomplete\ntype Deps struct{}\nfunc (Deps) readWorkers() ($) { panic(\"\") }\n",
			"[]int, error", "[]int, []recordrelations.Incomplete, error", 5, map[string]string{
				"lycaon/internal/recordrelations/readers.go": "package recordrelations\ntype Incomplete struct{}\ntype Readers struct { Workers func() ([]int, []Incomplete, error) }\n",
			},
		}, failclosed.Family, "internal/coordinationrecords:Deps.readWorkers"},
		{argumentCase{
			"coverage-issue-reasons-follow-typed-checks", "internal/projectroot/coverage.go",
			"package projectroot\nimport \"errors\"\nvar errFull = errors.New(\"full\")\ntype CoverageIssue struct{ Reason string }\nconst CoverageReasonScreeningIncomplete = \"screening\"\nconst CoverageReasonStorage = \"storage\"\n" +
				"func probe(err error) CoverageIssue {\n if $ { return CoverageIssue{Reason: CoverageReasonStorage} }\n return CoverageIssue{Reason: CoverageReasonScreeningIncomplete}\n}\n",
			"err != nil", "errors.Is(err, errFull)", 8, nil,
		}, classification.Family, "internal/projectroot/coverage.go:probe"},
		{argumentCase{
			"go-error-text-not-discriminator", "internal/worker/retry.go",
			"package worker\nimport (\"errors\"; \"strings\")\nvar errBusy = errors.New(\"busy\")\nfunc probe(err error) bool { return $ || strings.Contains(\"a\", \"b\") }\n",
			`strings.Contains(err.Error(), "busy")`, "errors.Is(err, errBusy)", 4, map[string]string{
				"lycaon/internal/db/errors.go": "package db\nimport \"errors\"\nvar ErrUniqueConflict = errors.New(\"conflict\")\n",
			},
		}, errortext.Family, "lycaon/internal/worker/retry.go:probe"},
		{argumentCase{
			"go-message-kind-and-payload-not-mixed", "internal/session/classify.go",
			"package session\nimport \"" + module + "pkg/api\"\nfunc probe(m api.Message) bool { return m.Kind == \"tool\"$ }\n",
			" && m.Report != nil", "", 3, map[string]string{
				"lycaon/pkg/api/message.go": "package api\ntype Report struct{}\ntype Message struct { Kind string; Report *Report }\n",
			},
		}, messageclassifier.Family, "lycaon/internal/session/classify.go:probe:Report"},
		{argumentCase{
			"oar-facts-have-evaluator-types", "internal/guidance/facts.go",
			"package guidance\nimport \"" + module + "internal/oarcore\"\ntype phase string\nfunc (p phase) String() string { return string(p) }\nfunc probe(p phase) { oarcore.Evaluate(map[string]any{\"phase\": $}) }\n",
			"p", "p.String()", 5, map[string]string{
				"lycaon/internal/oar/oar.go":      "package oar\n",
				"lycaon/internal/oarcore/core.go": "package oarcore\nfunc Evaluate(facts map[string]any) { for _, v := range facts { coerce(v) } }\nfunc coerce(v any) string { s, _ := v.(string); return s }\n",
			},
		}, untypedboundary.Family, "internal/guidance/facts.go:probe"},
		{argumentCase{
			"sql-arguments-are-driver-values", "internal/db/lease.go",
			"package db\nimport \"database/sql\"\ntype state string\ntype lease struct { State state }\nfunc bind(tx *sql.Tx, args ...any) { tx.Exec(\"SELECT ?\", args...) }\nfunc probe(tx *sql.Tx, l lease) { bind(tx, l$) }\n",
			"", ".State", 6, nil,
		}, untypedboundary.Family, "internal/db/lease.go:probe"},
		{argumentCase{
			"sql-arguments-are-driver-values", "internal/db/read.go",
			"package db\nimport \"database/sql\"\ntype shape struct{ N int }\ntype column struct{ into any }\nfunc (column) Scan(any) error { return nil }\nfunc probe(rows *sql.Rows, s shape) error { return rows.Scan($) }\n",
			"&s", "column{&s}", 6, nil,
		}, untypedboundary.Family, "internal/db/read.go:probe"},
		{argumentCase{
			"host-content-sources-are-declared", "internal/session/notice.go",
			"package session\nimport \"" + module + "pkg/api\"\nfunc probe() api.MessageContentPart { return api.MessageContentPart{Origin: api.MessageOriginHost, Source: $} }\n",
			`"notice"`, "api.ContentSourceNotice", 3, renderedTypes,
		}, renderedsurface.Family, "internal/session/notice.go:probe"},
		{argumentCase{
			"model-projected-writers-are-scoped", "internal/session/frame.go",
			"package session\nimport \"" + module + "pkg/requestframe\"\nfunc probe() requestframe.State { return requestframe.State{ModelProjected: $} }\n",
			"true", "false", 3, renderedTypes,
		}, renderedsurface.Family, "internal/session/frame.go:probe"},
		{argumentCase{
			"vocab-values-use-declared-constants", "internal/worker/state.go",
			"package worker\nimport \"" + module + "pkg/api\"\nfunc probe(s api.WorkerStatus) bool { return s == $ }\n",
			`"idle"`, "api.WorkerIdle", 3, vocabTypes,
		}, vocabtype.Family, "internal/worker/state.go:probe"},
		{argumentCase{
			"vocab-switches-and-defaults-are-exhaustive", "internal/worker/state.go",
			"package worker\nimport \"" + module + "pkg/api\"\nfunc probe(s api.WorkerStatus) bool { switch s { case $: return true }; return false }\n",
			"api.WorkerIdle", "api.WorkerIdle, api.WorkerBusy", 3, vocabTypes,
		}, vocabtype.Family, "internal/worker/state.go:probe"},
		{argumentCase{
			"vocab-field-producers-meet-fail-closed-consumers", "internal/worker/state.go",
			"package worker\nimport (\"errors\"; \"" + module + "pkg/api\")\ntype row struct{ Status api.WorkerStatus }\n" +
				"func label(r row) (string, error) { switch r.Status { case api.WorkerIdle: return \"Idle\", nil; default: return \"\", errors.New(\"unknown status\") } }\n" +
				"func probe() row { return row{Status: $} }\n",
			"api.WorkerBusy", "api.WorkerIdle", 5, vocabTypes,
		}, vocabtype.Family, "worker.row.Status=busy"},
		{argumentCase{
			"vocab-field-producers-meet-fail-closed-consumers", "internal/worker/alias.go",
			"package worker\nimport (\"errors\"; \"" + module + "pkg/api\")\ntype status = api.WorkerStatus\ntype row struct{ Status status }\n" +
				"func label(r row) (string, error) { switch r.Status { case api.WorkerIdle: return \"Idle\", nil; default: return \"\", errors.New(\"unknown status\") } }\n" +
				"func probe() row { return row{Status: $} }\n",
			"api.WorkerBusy", "api.WorkerIdle", 6, vocabTypes,
		}, vocabtype.Family, "worker.row.Status=busy"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			t.Parallel()
			tc.checkKey(t, tc.family, tc.key)
		})
	}
}

func TestTextBoundaryRules(t *testing.T) {
	const crash = "lycaon/internal/generation/native/src/error.rs"
	checkInputs(t, errortext.Family, []inputPair{
		catalogPair("rust-error-text-not-discriminator", crash, 2, crash+":busy",
			"fn busy(err: DeviceError) -> bool {\n    err.to_string().contains(\"busy\")\n}\n",
			"fn busy(err: DeviceError) -> bool {\n    err.code() == Code::Busy\n}\n", map[string]string{
				"lycaon/internal/generation/native/Cargo.toml": "",
				"lycaon-den/src-tauri/src/lib.rs":              "",
			}),
		catalogPair("rust-error-text-not-discriminator", "lycaon/internal/added/native/src/lib.rs", 2, "lycaon/internal/added/native/src/lib.rs:busy",
			"fn busy(err: DeviceError) -> bool {\n    err.to_string().contains(\"busy\")\n}\n",
			"fn busy(err: DeviceError) -> bool {\n    err.code() == Code::Busy\n}\n", map[string]string{
				crash: "// device errors\n", "lycaon/internal/added/native/Cargo.toml": "", "lycaon-den/src-tauri/src/lib.rs": "",
			}),
	})
	const rule = "lycaon/config/packs/example/rules/reply.yaml"
	checkInputs(t, providerboundary.Family, []inputPair{
		catalogPair("rules-and-templates-do-not-branch-on-model-or-provider", rule, 2, rule,
			"id: reply\nwhen: model_tier == 'small'\n", "id: reply\nwhen: phase == 'review'\n", nil),
	})
}
