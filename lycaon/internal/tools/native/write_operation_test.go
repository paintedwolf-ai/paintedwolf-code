package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestDeclinedReviewLeavesTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	testutil.FailErr(t, "seed", os.WriteFile(path, []byte("before\n"), 0o600))
	tctx := nativefixture.Context(dir)
	refusal := errors.New("fixture review declined")
	reviews := 0
	tctx.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { reviews++; return refusal }
	_, err := (&WriteTool{Boundary: nativefixture.Boundary(t)}).Apply(t.Context(), WriteInput{Path: "AGENTS.md", Content: "after\n", Admission: WriteConversational}, tctx)
	if !errors.Is(err, refusal) || reviews != 1 {
		t.Fatalf("review=%d err=%v", reviews, err)
	}
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read file", err)
	if string(raw) != "before\n" {
		t.Fatalf("refused mutation changed bytes: %q", raw)
	}
}
