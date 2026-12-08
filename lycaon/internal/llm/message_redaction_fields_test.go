package llm

import (
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every string of a message, its tool calls included, carries one secret.
func secretFilledMessage() api.Message {
	var msg api.Message
	testutil.FillFields(&msg, modelScreenGitHubToken)
	return msg
}

func TestStorageRedactionScreensEveryMessageField(t *testing.T) {
	out, written := redactMessageFields(t.Context(), modelScreenMatcher(t), secretFilledMessage(), nil)
	if left := testutil.FindText(out, modelScreenGitHubToken); len(left) > 0 || written == 0 {
		t.Fatalf("storage copy kept the secret at %v", left)
	}
}

func TestModelRequestRedactionScreensEveryMessageField(t *testing.T) {
	req := modelcall.CompletionRequest{Messages: []api.Message{secretFilledMessage()}}
	out := redactModelRequest(t.Context(), modelScreenMatcher(t), req, nil)
	if left := testutil.FindText(out.Messages, modelScreenGitHubToken); len(left) > 0 {
		t.Fatalf("request copy kept the secret at %v", left)
	}
}

func TestModelRequestInspectionSeesEveryMessageField(t *testing.T) {
	msg := secretFilledMessage()
	hits := inspectModelRequest(t.Context(), modelScreenMatcher(t), modelcall.CompletionRequest{Messages: []api.Message{msg}})
	if want := len(testutil.FindText(msg, modelScreenGitHubToken)); len(hits) != want {
		t.Fatalf("inspection found %d secrets, want one in each of %d fields", len(hits), want)
	}
}
