package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// writeHostRefusal adds the host's refusal to the stopped statement's stderr
// in shell voice beside the structured refusal.
func writeHostRefusal(streams commandprogram.Streams, command, form, code string) {
	writeShellRefusal(streams.Error, command, form, code, nil, nil)
}

func writeShellRefusal(w io.Writer, command, subject, code string, policyCopy map[string]string, facts map[string]any) {
	if w == nil || code == "" {
		return
	}
	if subject == "" || strings.HasPrefix(subject, "-") {
		subject = "request"
	}
	reason, _ := facts["parser_message"].(string)
	if reason == "" {
		reason = strings.TrimSpace(policyCopy["cause"])
	}
	if reason == "" {
		reason = strings.TrimSpace(policyCopy["what"])
	}
	if reason == "" {
		reason = catalogShellReason(code, command, facts)
	}
	if reason == "" {
		return
	}
	reason = strings.Join(strings.Fields(reason), " ")
	_, _ = fmt.Fprintf(w, "%s: %s: %s [%s]\n", command, subject, strings.TrimSuffix(reason, "."), code)
}

// writeUncodedFailure reports a failure that has no policy code. Whoever ended
// ctx reports that, as does a producer that ended early, and a consumer that has
// read enough is no failure. A wait that ran out inside a running program is one.
// A command told to be quiet about its failure stays quiet.
func writeUncodedFailure(ctx context.Context, w io.Writer, command, subject string, cause error) {
	var executor commandprogram.ExecutorClosure
	if w == nil || cause == nil || ctx.Err() != nil ||
		errors.Is(cause, commandprogram.ErrConsumerClosed) ||
		(errors.As(cause, &executor) && executor.ExpectedConsumerClosure()) ||
		errors.Is(cause, commandprogram.ErrStageIncomplete) {
		return
	}
	if errornode.Direct[*commandprogram.QuietFailure](cause) != nil {
		return
	}
	reason := strings.Join(strings.Fields(cause.Error()), " ")
	var errno syscall.Errno
	if errors.As(cause, &errno) {
		reason = projectpaths.UtilityMessage(errno)
	}
	if subject != "" {
		command += ": " + subject
	}
	_, _ = fmt.Fprintf(w, "%s: %s\n", command, reason)
}

func catalogShellReason(code, command string, facts map[string]any) string {
	catalog, err := guidance.LoadHintConfigStock()
	if err != nil || catalog == nil {
		return ""
	}
	entry, ok := catalog.HintCodes[code]
	if !ok {
		return ""
	}
	// A refusal passed on by another command names the one it refused.
	data := map[string]any{"command": command}
	maps.Copy(data, facts)
	data["rejection_code"] = code
	what, cause, _ := guidance.RenderHintFields(context.Background(), code, entry, data, nil)
	if cause = strings.TrimSpace(cause); cause != "" {
		return cause
	}
	return strings.TrimSpace(what)
}

func writeRejectRefusal(streams commandprogram.Streams, command string, cause error) {
	reject := toolrejection.AsToolReject(cause)
	if streams.Error == nil || reject == nil {
		return
	}
	subject := ""
	for _, key := range []string{"word", "path", "destination", "url", "host", "operand", "job", "signal", "pattern"} {
		if val, _ := reject.Data[key].(string); val != "" {
			subject = val
			break
		}
	}
	var policyCopy map[string]string
	if refusal, ok := guidance.RefusalFromError(cause); ok {
		policyCopy = refusal.Copy
	}
	writeShellRefusal(streams.Error, command, subject, reject.Code.String(), policyCopy, reject.Data)
}
