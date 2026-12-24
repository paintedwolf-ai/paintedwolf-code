package queryengine

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

func TestRecordRelationsCatalogAdapterAndDiscovery(t *testing.T) {
	customRels := []recordrelations.Relation{
		{
			Name:        "messages",
			Database:    recordrelations.RecordsDatabase,
			Kind:        recordrelations.SessionKind,
			Persistable: false,
			Columns:     []string{"message_id", "body"},
			Watch:       &recordrelations.Watch{UnwatchableReason: recordrelations.UnwatchableFeedsDelivery},
		},
		{
			Name:        "scan_findings",
			Database:    recordrelations.RecordsDatabase,
			Kind:        recordrelations.SandboxKind,
			Persistable: true,
			Columns:     []string{"finding_id", "severity", "state"},
			Watch: &recordrelations.Watch{
				Kind:          recordrelations.WatchKindState,
				RevisionScope: recordrelations.WatchScopeProject,
				RevisionInputs: []recordrelations.WatchRevisionInput{
					{Store: "main", Table: "scan_findings", Contract: recordrelations.WatchContractTransactional},
				},
				Keys: []recordrelations.WatchKey{
					{Columns: []string{"finding_id"}, Stability: recordrelations.WatchKeyStable, Disclosure: recordrelations.WatchKeyRetained},
				},
			},
		},
	}

	cat := NewRecordRelationsCatalog(CatalogAdapterOptions{Relations: customRels})

	// 1. Watchable relation admitted cleanly via sqlshape.Analyze.
	authOK := sqlshape.AuthorizerFacts{
		Compiled: true,
		Reads: []sqlshape.AuthorizerRead{
			{Schema: "main", Relation: "scan_findings", Column: "finding_id"},
			{Schema: "main", Relation: "scan_findings", Column: "state"},
		},
	}
	ana, ref := sqlshape.Analyze(sqlshape.AnalyzeRequest{
		SQL:  "SELECT finding_id, state FROM scan_findings WHERE state = 'open'",
		Mode: sqlshape.ModeChange,
		Keys: []string{"finding_id"},
	}, cat, authOK)
	if ref != nil {
		t.Fatalf("expected scan_findings admitted, got refusal %+v", ref)
	}
	if ana.KeyStability != sqlshape.KeyStable || ana.KeyDisclosure != sqlshape.KeyDisclosureRetained {
		t.Fatalf("expected stable/retained key metadata, got stability=%s disclosure=%s", ana.KeyStability, ana.KeyDisclosure)
	}

	// 2. Never-watchable relation (messages) refused with feeds_delivery.
	authMsg := sqlshape.AuthorizerFacts{
		Compiled: true,
		Reads:    []sqlshape.AuthorizerRead{{Schema: "main", Relation: "messages", Column: "message_id"}},
	}
	_, ref = sqlshape.Analyze(sqlshape.AnalyzeRequest{
		SQL:         "SELECT message_id FROM messages",
		Mode:        sqlshape.ModeSatisfied,
		Destination: "session_wake",
	}, cat, authMsg)
	if ref == nil || ref.Reason != sqlshape.RefusalRelationNotWatchable || ref.CatalogReason != sqlshape.NonWatchableFeedsDelivery {
		t.Fatalf("expected relation_not_watchable for messages, got %+v", ref)
	}
}
