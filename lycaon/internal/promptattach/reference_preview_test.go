package promptattach

import (
	"github.com/lycaon/lycaon/pkg/api/apitest"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/promptattach/attacherr"
	"github.com/lycaon/lycaon/pkg/api"
)

type endlessReferenceText struct{ read int }

func (r *endlessReferenceText) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	r.read += len(p)
	return len(p), nil
}

func TestExternalReferencePreviewBoundsReadsAndMarksTruncation(t *testing.T) {
	reader := &endlessReferenceText{}
	budget := &TurnPreviewBudget{remaining: 80, maxBodyPreview: 80, maxLargeText: 80, largeTextThreshold: 1}
	fence := externalReferencePreview(reader, "big.txt", "text/plain", "[User attached file: /big.txt]", 1<<40, 0, 0, budget)
	if reader.read > 84 || budget.remaining != 0 {
		t.Fatalf("read=%d remaining=%d", reader.read, budget.remaining)
	}
	if !strings.Contains(fence, `truncated="true"`) || !strings.Contains(fence, "1099511627776 bytes") {
		t.Fatalf("fence=%s", fence)
	}
}

func TestExternalReferenceSelectionStreamsToRequestedLines(t *testing.T) {
	budget := &TurnPreviewBudget{remaining: 100, maxBodyPreview: 100, maxLargeText: 100, largeTextThreshold: 1}
	fence := externalReferencePreview(strings.NewReader("one\ntwo\nthree\nfour"), "notes.txt", "text/plain", "[User attached file: /notes.txt:2-3]", 18, 2, 3, budget)
	if !strings.Contains(fence, "two\nthree") || strings.Contains(fence, "four") {
		t.Fatalf("fence=%s", fence)
	}
	reader := &endlessReferenceText{}
	if got := selectedReferencePreview(reader, "big.txt", "text/plain", "hint", 2, 3, 80); got != "" {
		t.Fatalf("long line preview=%s", got)
	}
	if reader.read > 80 {
		t.Fatalf("unbounded line read=%d", reader.read)
	}
}

func TestSelectedReferencePreviewPreservesBlankFirstLineAndExactFitTruncation(t *testing.T) {
	t.Run("blank first line preserved", func(t *testing.T) {
		hint := "hint"
		got := selectedReferencePreview(strings.NewReader("before\n\nsecond\nthird"), "notes.txt", "text/plain", hint, 2, 3, 200)
		if !strings.Contains(got, "hint\n\nsecond") {
			t.Fatalf("blank first line lost in preview: %q", got)
		}
		if strings.Contains(got, `truncated="true"`) {
			t.Fatalf("unexpected truncation on complete selection: %q", got)
		}
	})

	t.Run("exact allowance fit with more lines marks truncated", func(t *testing.T) {
		hint := "h"
		// Selected lines 1-3 are "aaaa", "bbbb", "cccc".
		// limit = allowance - len(hint) - 1 = 4 -> line 1 ("aaaa") fills limit exactly,
		// while lines 2-3 remain in the selected range.
		got := selectedReferencePreview(strings.NewReader("aaaa\nbbbb\ncccc"), "notes.txt", "text/plain", hint, 1, 3, len(hint)+1+4)
		if !strings.Contains(got, `truncated="true"`) {
			t.Fatalf("exact-fit preview with remaining lines missed truncated flag: %q", got)
		}
	})
}

func TestExternalReferenceRejectsSpecialFile(t *testing.T) {
	if !filepath.IsAbs(os.DevNull) {
		return
	}
	_, err := IngestReferences(ReferenceDeps{SessionProjectID: "project"}, nil, []api.PromptReferencePart{
		apitest.NewPromptReferenceExternalFile(api.PromptReferenceExternalFilePart{ProjectID: "project", Path: os.DevNull}),
	})
	if attacherr.CodeOf(err) != attacherr.CodeUnsupported {
		t.Fatalf("special file err=%v", err)
	}
}

var _ io.Reader = (*endlessReferenceText)(nil)
