package observability

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRedactMessagesForCaptureScreensEveryMessageField(t *testing.T) {
	SetCaptureRedactor(func(value string) string {
		return strings.ReplaceAll(value, secretValues[0], "[REDACTED]")
	})
	t.Cleanup(func() { SetCaptureRedactor(nil) })
	var msg api.Message
	testutil.FillFields(&msg, secretValues[0])
	out := RedactMessagesForCapture([]api.Message{msg})
	if left := testutil.FindText(out, secretValues[0]); len(left) > 0 {
		t.Fatalf("capture kept the secret at %v", left)
	}
	if len(testutil.FindText(msg, secretValues[0])) == 0 {
		t.Fatal("capture redaction changed the caller's message")
	}
}
