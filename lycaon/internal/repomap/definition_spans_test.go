package repomap

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDefinitionSpansDistinguishesEmptyAndUnsupported(t *testing.T) {
	spans, language, supported, err := DefinitionSpans(t.Context(), "go", "", []byte("package p\n"))
	testutil.FailErr(t, "analyze empty Go file", err)
	if len(spans) != 0 || language != "go" || !supported {
		t.Fatalf("empty source = %v, %q, %v", spans, language, supported)
	}
	spans, language, supported, err = DefinitionSpans(t.Context(), "unknown-grammar", "", []byte("anything"))
	testutil.FailErr(t, "analyze unsupported language", err)
	if len(spans) != 0 || language != "" || supported {
		t.Fatalf("unsupported source = %v, %q, %v", spans, language, supported)
	}
}

func TestDefinitionSpansReportsCanceledParse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spans, _, _, err := DefinitionSpans(ctx, "go", "", []byte("package p\nfunc Present() {}\n"))
	if !errors.Is(err, ErrDefinitionIncomplete) || !errors.Is(err, context.Canceled) || len(spans) != 0 {
		t.Fatalf("canceled definition analysis = %v, %v; want typed incomplete", spans, err)
	}
}
