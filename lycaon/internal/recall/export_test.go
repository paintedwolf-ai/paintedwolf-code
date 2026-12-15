package recall_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAnswerExportModeSelectsBeyondInlineHitAndBodyCaps(t *testing.T) {
	f := newFixture(t)
	st := store.NewSQL(f.db)
	st.SetDataDir(f.dataDir)

	// Seed more observations than recall.DefaultLimit (20), each with a retained
	// body longer than recall.BodyMaxLines.
	const totalHits = recall.DefaultLimit + 5
	longBody := strings.Split(strings.TrimSuffix(strings.Repeat("retained-line\n", recall.BodyMaxLines+10), "\n"), "\n")
	for i := range totalHits {
		handle := fmt.Sprintf("read#%d", i+1)
		path := fmt.Sprintf("pkg/file%02d.go", i+1)
		testutil.FailErr(t, "store observation "+handle, st.Evidence.UpsertEvidenceRecord(t.Context(), workerSession, evidence.Record{
			Handle: handle, Kind: "read", Path: path, Body: longBody,
		}))
		f.seed(t, evidenceRow(fmt.Sprintf("ev-%02d", i+1), workerSession, handle, path, "exporttoken"))
	}

	// Ordinary Answer is capped at DefaultLimit and withholds inline bodies past BodyInlineMaxHits.
	normal, err := f.svc.Answer(t.Context(), recall.Request{
		Query:  "exporttoken",
		Widen:  recall.WidenDefault,
		Caller: coordinator(),
	})
	testutil.FailErr(t, "normal Answer", err)
	if len(normal.Hits) != recall.DefaultLimit {
		t.Fatalf("normal Answer hits = %d, want DefaultLimit=%d", len(normal.Hits), recall.DefaultLimit)
	}
	if len(normal.Hits[0].Body) != 0 {
		t.Fatalf("normal Answer should withhold inline bodies past BodyInlineMaxHits, got %d lines", len(normal.Hits[0].Body))
	}

	// ExportMode selects beyond DefaultLimit and attaches complete retained bodies beyond BodyMaxLines!
	exported, err := f.svc.Answer(t.Context(), recall.Request{
		Query:      "exporttoken",
		Widen:      recall.WidenDefault,
		ExportMode: true,
		Caller:     coordinator(),
	})
	testutil.FailErr(t, "ExportMode Answer", err)
	if len(exported.Hits) != totalHits {
		t.Fatalf("ExportMode hits = %d, want all %d", len(exported.Hits), totalHits)
	}
	for i, hit := range exported.Hits {
		if len(hit.Body) != len(longBody) || hit.BodyTruncated {
			t.Fatalf("hit %d body len=%d truncated=%v, want complete %d lines", i, len(hit.Body), hit.BodyTruncated, len(longBody))
		}
	}
}
