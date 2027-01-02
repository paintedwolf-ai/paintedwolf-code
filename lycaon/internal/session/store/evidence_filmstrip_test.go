package store

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCommitEvidenceToolResult_filmstripMintsFrameHandles(t *testing.T) {
	store := newSQLTestStore(t, "proj")
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{}, "proj")
	testutil.FailErr(t, "create session in store", err)
	body := `{"capture":"filmstrip","mime":"application/vnd.lycaon.filmstrip+zip","log":[],"state":{},"snapshot":{},"frames":[
		{"index":0,"caption":"initial","state":{"n":0},"snapshot":{"text":"empty"}},
		{"index":1,"caption":"click #load","state":{"n":1},"snapshot":{"text":"gamma"}}
	]}`
	handle, patched, err := store.Evidence.CommitEvidenceToolOutput(ctx, sess.ID, "/tmp", "capture_page", map[string]any{"capture": "filmstrip"}, evidence.ToolOutput{Body: body}, "", nil)
	testutil.FailErr(t, "store.CommitEvidenceToolResult failed", err)
	if handle != "page#3" {
		t.Fatalf("parent handle=%q want page#3 (2 frames + parent)", handle)
	}
	var parsed struct {
		Frames []struct {
			Index          int    `json:"index"`
			Caption        string `json:"caption"`
			EvidenceHandle string `json:"evidence_handle"`
		} `json:"frames"`
	}
	testutil.FailErr(t, "unmarshal patched filmstrip", json.Unmarshal([]byte(patched), &parsed))
	if len(parsed.Frames) != 2 {
		t.Fatalf("parsed frames len = %d, want 2: %s", len(parsed.Frames), patched)
	}
	ledger, err := store.Evidence.LoadLedger(ctx, sess.ID)
	testutil.FailErr(t, "store.LoadLedger failed", err)

	wantTokens := []string{`"text":"empty"`, `"text":"gamma"`}
	for i, frame := range parsed.Frames {
		rec, ok := ledger.Handles[frame.EvidenceHandle]
		if !ok {
			t.Fatalf("frame %d advertised handle %q missing from ledger", i, frame.EvidenceHandle)
		}
		if rec.FrameIndex != i+1 {
			t.Fatalf("frame %d handle %q has FrameIndex=%d, want %d", i, frame.EvidenceHandle, rec.FrameIndex, i+1)
		}
		if okVerify, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: wantTokens[i]}); !okVerify {
			t.Fatalf("frame %d handle %q body did not verify %s", i, frame.EvidenceHandle, wantTokens[i])
		}
		other := wantTokens[1-i]
		if okWrong, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: other}); okWrong {
			t.Fatalf("frame %d handle %q unexpectedly matched other frame token %s", i, frame.EvidenceHandle, other)
		}
	}
	parent, ok := ledger.Handles["page#3"]
	if !ok || parent.FrameIndex != 0 {
		t.Fatalf("parent = %#v", parent)
	}
}
