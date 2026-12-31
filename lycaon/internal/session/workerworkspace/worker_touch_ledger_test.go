package workerworkspace_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
)

func TestWorkerTouchLedgerRecordAndClear(t *testing.T) {
	ledger := workerworkspace.NewTouchLedger()
	ledger.RecordTouch("job-1", layeredfs.QualifiedPath{Rel: "internal/a.go"}, nil, "")
	ledger.RecordTouch("job-1", layeredfs.QualifiedPath{Rel: "internal/b.go"}, nil, "")
	paths := ledger.Paths("job-1")
	if len(paths) != 2 || paths[0] != "internal/a.go" {
		t.Fatalf("paths = %#v", paths)
	}
	ledger.ClearJob("job-1")
	if len(ledger.Paths("job-1")) != 0 {
		t.Fatal("expected cleared touches")
	}
}
