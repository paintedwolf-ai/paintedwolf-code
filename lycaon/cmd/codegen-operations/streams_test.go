package main

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Only an operation whose success response is an event stream streams.
func TestOperationStreamsFollowsItsSuccessContent(t *testing.T) {
	t.Parallel()
	const source = `
paths:
  /v1/events:
    get:
      operationId: subscribe
      responses:
        "200": {content: {text/event-stream: {schema: {type: string}}}}
  /v1/items:
    get:
      operationId: listItems
      responses:
        "200": {content: {application/json: {schema: {type: object}}}}
        "406": {content: {text/event-stream: {schema: {type: string}}}}
`
	var spec document
	testutil.FailErr(t, "read fixture", yaml.Unmarshal([]byte(source), &spec))
	operations, err := loadOperations(spec)
	testutil.FailErr(t, "load operations", err)
	streams := map[string]bool{}
	for _, op := range operations {
		streams[op.ID] = op.Streams
	}
	if !streams["subscribe"] || streams["listItems"] {
		t.Fatalf("streams %v, want only subscribe", streams)
	}
	generated, err := renderGo(operations, "1.0")
	testutil.FailErr(t, "render Go operations", err)
	for _, literal := range []string{
		`generatedOperation{ID: "subscribe", Method: "GET", Path: "/v1/events", Streams: true}`,
		`generatedOperation{ID: "listItems", Method: "GET", Path: "/v1/items"}`,
	} {
		if !strings.Contains(string(generated), literal) {
			t.Errorf("generated Go lost operation stream contract %s", literal)
		}
	}
}
