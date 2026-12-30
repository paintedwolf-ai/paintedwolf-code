package app

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestWorkerRowTaskUsesOnlyTheSessionsSchema(t *testing.T) {
	unread := errors.New("catalog read failed")
	args := map[string]any{"workflow_work_id": "leg", "results_ahead": int64(4)}
	view := &catalogview.View{ToolSchemas: &toolschema.Config{Tools: map[string]toolschema.Entry{}}}
	for _, unavailable := range []*catalogview.View{nil, {}, view} {
		if err := validateWorkerRowTask(unavailable, args); err == nil {
			t.Fatal("accepted a task without a schema")
		}
	}
	view.ToolSchemas.Tools["task"] = toolschema.Entry{Schema: map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{"workflow_work_id": map[string]any{"const": "leg"}},
	}}
	view.Unavailable = unread
	if err := validateWorkerRowTask(view, args); !errors.Is(err, unread) {
		t.Fatalf("used an unreadable catalog: %v", err)
	}
	view.Unavailable = nil
	if err := validateWorkerRowTask(view, args); err != nil || args["results_ahead"] != int64(4) {
		t.Fatalf("row-only bound: args %v, error %v", args, err)
	}
	args["workflow_work_id"] = "other"
	if rejected := toolrejection.AsToolReject(validateWorkerRowTask(view, args)); rejected == nil || rejected.Code != policycode.ToolArgsInvalid {
		t.Fatalf("ignored the session task constraint: %+v", rejected)
	}
}
