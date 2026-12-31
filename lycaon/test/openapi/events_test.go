package openapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestBundledEventSchemasCompileEveryDeclaredTopic(t *testing.T) {
	schemas, err := BundledEventSchemas()
	testutil.FailErr(t, "BundledEventSchemas", err)

	topics := wire.AllEventTopicValues()
	if len(topics) == 0 {
		t.Fatal("expected declared event topics")
	}
	for _, topic := range topics {
		if _, ok := schemas.compiled[topic]; !ok {
			t.Errorf("declared topic %q was not compiled by BundledEventSchemas", topic)
		}
	}
}

func TestEventSchemasCompileAllReportsMissingTopicSchema(t *testing.T) {
	docsDir := t.TempDir()
	eventsDir := filepath.Join(docsDir, "schemas", "events")
	testutil.FailErr(t, "mkdir events dir", os.MkdirAll(eventsDir, 0o750))
	topics := wire.AllEventTopicValues()
	for _, topic := range topics[1:] {
		path := filepath.Join(eventsDir, string(topic)+".json")
		testutil.FailErr(t, "write topic schema", os.WriteFile(path, []byte(`{"type":"object"}`), 0o600))
	}

	schemas := NewEventSchemas(docsDir)
	err := schemas.CompileAll()
	if err == nil {
		t.Fatalf("CompileAll succeeded despite missing schema for %q", topics[0])
	}
	if !strings.Contains(err.Error(), string(topics[0])) {
		t.Fatalf("CompileAll error = %v, want mention of missing topic %q", err, topics[0])
	}
}
