package prompts_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRecallMayWidenFollowsRenderRole(t *testing.T) {
	coordReader, err := prompts.DeclaredReader(nil, "implement_investigate")
	testutil.FailErr(t, "DeclaredReader implement_investigate", err)
	coordinator := coordReader.Facts()
	if v, _ := coordinator["recall_may_widen"].(bool); !v {
		t.Fatalf("coordinator vars must allow widening: %#v", coordinator["recall_may_widen"])
	}
	workerReader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	worker := workerReader.Facts()
	if v, ok := worker["recall_may_widen"].(bool); !ok || v {
		t.Fatalf("worker vars must deny widening: %#v", worker["recall_may_widen"])
	}
}
