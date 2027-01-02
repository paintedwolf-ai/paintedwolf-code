package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestDomainAuthorities(t *testing.T) {
	t.Parallel()
	const module = "github.com/lycaon/lycaon/"
	catalogStore := map[string]string{
		"lycaon/internal/llm/modelinfo/snapshot.go":                            "package modelinfo\nfunc StoreCatalogSnapshot() {}\nfunc ReadCatalog() {}\n",
		"lycaon/internal/llm/providerprofile/publish.go":                       "package providerprofile\nimport \"" + module + "internal/llm/modelinfo\"\nfunc PublishCatalogSnapshot() { modelinfo.StoreCatalogSnapshot() }\nfunc PublishCatalogRules() {}\nfunc ReadCatalog() {}\n",
		"lycaon/internal/llm/providerprofile/providerprofiletest/publisher.go": "package providerprofiletest\nfunc Publish() {}\nfunc RestoreOnCleanup() {}\n",
	}
	testTrees := map[string]string{
		"lycaon/internal/sample/sample_test.go": "package sample\n",
		"lycaon/cmd/sample/sample_test.go":      "package sample\n",
		"lycaon/pkg/sample/sample_test.go":      "package sample\n",
		"lycaon/test/sample/sample_test.go":     "package sample\n",
	}
	platforms := map[string]string{}
	for dir := range forbiddencalls.RuntimePlatformBoundaries {
		platforms["lycaon/"+dir+"/host.go"] = "package host\nimport \"runtime\"\nconst OS = runtime.GOOS\n"
	}
	for _, tc := range []struct {
		argumentCase
		key string
	}{
		{argumentCase{
			"catalog-snapshots-publish-through-providerprofile", "internal/app/catalog.go",
			"package app\nimport (\"" + module + "internal/llm/modelinfo\"; \"" + module + "internal/llm/providerprofile\")\nfunc read() { modelinfo.ReadCatalog(); providerprofile.ReadCatalog() }\nfunc probe() { $() }\n",
			"modelinfo.StoreCatalogSnapshot", "providerprofile.PublishCatalogSnapshot", 4, catalogStore,
		}, "internal/app/catalog.go:probe"},
		{argumentCase{
			"tests-publish-catalog-through-scoped-helper", "internal/app/catalog_test.go",
			"package app\nimport (\"testing\"; \"" + module + "internal/llm/providerprofile\")\nfunc TestCatalog(t *testing.T) { providerprofile.$() }\n",
			"PublishCatalogRules", "ReadCatalog", 3, invariantstest.With(testTrees, catalogStore),
		}, "internal/app/catalog_test.go"},
		{argumentCase{
			"closeout-observations-use-single-assembly-source", "internal/app/pending.go",
			"package app\nimport \"" + module + "internal/llm/modelcall\"\nfunc probe(assembled modelcall.CloseoutObservations) modelcall.CloseoutObservations { return $ }\n",
			"modelcall.CloseoutObservations{}", "assembled", 3, map[string]string{
				"lycaon/internal/llm/modelcall/closeout.go":           "package modelcall\ntype CloseoutObservations struct{}\n",
				"lycaon/internal/session/verification/summary.go":     "package verification\nfunc AssemblyVerificationSummary() {}\n",
				"lycaon/internal/session/closeoutassembly/observe.go": "package closeoutassembly\nimport (\"" + module + "internal/llm/modelcall\"; \"" + module + "internal/session/verification\")\nfunc executionObservationPayload() modelcall.CloseoutObservations { verification.AssemblyVerificationSummary(); return modelcall.CloseoutObservations{} }\n",
				"lycaon/internal/api/pending.go":                      "package api\ntype harnessPendingDTO struct{}\n",
			},
		}, "internal/app/pending.go:probe"},
		{argumentCase{
			"command-outputs-publish-through-materialization", "internal/app/output.go",
			"package app\nimport \"" + module + "internal/scratch\"\nfunc probe() { scratch.$() }\n",
			"PublishCommandOutput", "ReadCommandOutput", 3, map[string]string{
				"lycaon/internal/scratch/output.go":              "package scratch\nfunc PublishCommandOutput() {}\nfunc ReadCommandOutput() {}\n",
				"lycaon/internal/tools/native/command/output.go": "package command\nimport \"" + module + "internal/scratch\"\ntype ProgramRuntime struct{}\nfunc (ProgramRuntime) materializeProgramOutputs() { scratch.PublishCommandOutput() }\n",
			},
		}, "internal/app/output.go:probe"},
		{argumentCase{
			"download-egress-classes-use-httpclient-download", "internal/browserengine/fetch.go",
			"package browserengine\nimport (\"" + module + "internal/egressclass\"; \"" + module + "internal/httpclient\")\nfunc install() { httpclient.Download(egressclass.BrowserEngineDownload) }\nfunc probe() { httpclient.$(egressclass.BrowserEngineDownload) }\n",
			"Bounded", "FixedPublicDownload", 4, map[string]string{
				"lycaon/internal/egressclass/class.go": "package egressclass\ntype ID string\nconst BrowserEngineDownload ID = \"browser_engine_download\"\nfunc All() {}\n",
				"lycaon/internal/httpclient/client.go": "package httpclient\nfunc Download(any) {}\nfunc FixedPublicDownload(any) {}\nfunc Bounded(any) {}\n",
			},
		}, "internal/browserengine/fetch.go:probe"},
		{argumentCase{
			"refusal-witnesses-use-source-identity", "test/contract/refusal_test.go",
			"package contract\nimport \"" + module + "test/contract/internal/rejectinventory\"\nfunc probe(w rejectinventory.Witness) bool { return w.$ }\n",
			"Line == 40", "Func == \"refuse\"", 3, invariantstest.With(testTrees, map[string]string{
				"lycaon/test/contract/internal/rejectinventory/witness.go": "package rejectinventory\ntype Witness struct { Func string; Line int }\n",
			}),
		}, "test/contract/refusal_test.go:probe"},
		{argumentCase{
			"review-details-minted-only-in-review-domain", "internal/app/review.go",
			"package app\nimport \"" + module + "internal/workflow/review/reviewdetails\"\nfunc probe() { reviewdetails.$() }\n",
			"Mint", "Read", 3, map[string]string{
				"lycaon/internal/workflow/review/internal/reviewmint/permit.go": "package reviewmint\nfunc IssuePermit() {}\n",
				"lycaon/internal/workflow/review/reviewdetails/details.go":      "package reviewdetails\nfunc Mint() {}\nfunc Read() {}\n",
				"lycaon/internal/workflow/review/facts.generated.go":            "package review\nimport (\"" + module + "internal/workflow/review/internal/reviewmint\"; \"" + module + "internal/workflow/review/reviewdetails\")\nfunc projectReviewDetails() { reviewmint.IssuePermit(); reviewdetails.Mint() }\n",
				"lycaon/internal/workflow/review/submit_verdict_tool.go":        "package review\nfunc rejectSubmitVerdict() { projectReviewDetails() }\n",
			},
		}, "internal/app/review.go:probe"},
		{argumentCase{
			"runtime-platform-checks-live-in-declared-boundaries", "internal/app/host.go",
			"package app\nimport \"runtime\"\nfunc probe() string { return runtime.$ }\n",
			"GOOS", "Version()", 3, platforms,
		}, "internal/app/host.go:probe"},
		{argumentCase{
			"worker-summary-cards-append-through-cards-project", "internal/session/workerresults/cards.go",
			"package workerresults\nimport (\"" + module + "internal/session/store\"; \"" + module + "pkg/api\")\ntype Cards struct{ rows store.TranscriptRepository }\nfunc (c Cards) ProjectOccurrence() { c.rows.$() }\ntype TranscriptWriter interface{ Append() }\nfunc workerCompletionMessage() api.Message { return api.Message{WorkerSummary: \"done\"} }\n",
			"RewriteMessage", "AppendMessage", 4, transcriptPackages,
		}, "internal/session/workerresults/cards.go:Cards.ProjectOccurrence:RewriteMessage"},
		{argumentCase{
			"worker-summary-cards-append-through-cards-project", "internal/session/workerresults/cards.go",
			"package workerresults\nimport \"" + module + "pkg/api\"\ntype Cards struct{}\nfunc (Cards) ProjectOccurrence() {}\ntype TranscriptWriter interface{ Append(); $() }\nfunc workerCompletionMessage() api.Message { return api.Message{WorkerSummary: \"done\"} }\n",
			"Amend", "Close", 5, transcriptPackages,
		}, "internal/session/workerresults/cards.go:<package>:Amend"},
		{argumentCase{
			"catalog-tools-state-no-uncoded-outcome", "internal/tools/fetch.go",
			"package tools\nimport \"" + module + "pkg/api\"\nfunc probe() api.ToolResultOutcome { return api.$ }\n",
			"ToolResultFailed", "ToolResultCompleted", 3, map[string]string{
				"docs/openapi/vocab/ToolResultOutcome.yaml": "name: ToolResultOutcome\ngroups: {unsuccessful: Failed calls}\nvalues:\n  - {id: completed}\n  - {id: failed, groups: [unsuccessful]}\n",
				"lycaon/pkg/api/outcome.go":                 "package api\ntype ToolResultOutcome string\nconst ToolResultCompleted ToolResultOutcome = \"completed\"\nconst ToolResultFailed ToolResultOutcome = \"failed\"\n",
			},
		}, "internal/tools/fetch.go:probe"},
	} {
		t.Run(tc.rule+" "+tc.bad, func(t *testing.T) {
			t.Parallel()
			tc.checkKey(t, forbiddencalls.Family, tc.key)
		})
	}
}

// Every statement that changes a stored message counts as an update.
func TestStatementsThatUpdateMessages(t *testing.T) {
	t.Parallel()
	for _, sql := range []string{
		"UPDATE\n  messages SET body = ?",
		"UPDATE OR IGNORE messages SET body = ?",
		"REPLACE INTO messages (id) VALUES (?)",
		"INSERT OR REPLACE INTO messages (id) VALUES (?)",
		"INSERT INTO messages (id) VALUES (?)\nON CONFLICT (id) DO UPDATE SET body = excluded.body",
		"DELETE FROM messages WHERE id = ?",
	} {
		argumentCase{
			"worker-summary-cards-append-through-cards-project", "internal/session/workerresults/cards.go",
			"package workerresults\nimport (\"github.com/lycaon/lycaon/internal/session/store\"; \"github.com/lycaon/lycaon/pkg/api\")\ntype Cards struct{ rows store.TranscriptRepository }\nfunc (c Cards) probe() { c.rows.$() }\nfunc (Cards) ProjectOccurrence() {}\ntype TranscriptWriter interface{ Append() }\nfunc workerCompletionMessage() api.Message { return api.Message{WorkerSummary: \"done\"} }\n",
			"RewriteMessage", "AppendMessage", 4, invariantstest.With(transcriptPackages, map[string]string{
				"lycaon/internal/db/queries/messages.sql": "-- name: ReplaceMessage :exec\n" + sql + ";\n\n-- name: InsertMessage :exec\n-- DELETE FROM messages is another query.\nINSERT INTO messages (id) VALUES (?);\n",
			}),
		}.runKey(t, sql, "internal/session/workerresults/cards.go:Cards.probe:RewriteMessage")
	}
}

// The transcript implements the writer of the worker results, and two of its
// methods reach a query that updates a stored message.
var transcriptPackages = map[string]string{
	"lycaon/pkg/api/message.go":                  "package api\ntype Message struct{ WorkerSummary string }\n",
	"lycaon/internal/db/queries/messages.sql":    "-- name: ReplaceMessage :exec\nUPDATE messages SET body = ? WHERE id = ?;\n\n-- name: InsertMessage :exec\nINSERT INTO messages (id) VALUES (?);\n",
	"lycaon/internal/db/queries.go":              "package db\ntype Queries struct{}\nfunc (Queries) ReplaceMessage() {}\nfunc (Queries) InsertMessage() {}\n",
	"lycaon/internal/session/store/rows.go":      "package store\nimport \"github.com/lycaon/lycaon/internal/db\"\ntype TranscriptRepository struct{ q db.Queries }\nfunc (r TranscriptRepository) RewriteMessage() { r.replace() }\nfunc (r TranscriptRepository) replace() { r.q.ReplaceMessage() }\nfunc (r TranscriptRepository) AppendMessage() { r.q.InsertMessage() }\n",
	"lycaon/internal/session/transcript/tape.go": "package transcript\nimport \"github.com/lycaon/lycaon/internal/session/store\"\ntype Transcript struct{ rows store.TranscriptRepository }\nfunc (t Transcript) Append() { t.rows.AppendMessage() }\nfunc (t Transcript) Amend() { t.rows.RewriteMessage() }\nfunc (Transcript) Close() {}\n",
}
