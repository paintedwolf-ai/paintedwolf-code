package inject

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// MeasureMessageFraming renders sample messages through a pack and returns the
// bytes it writes around them. It refuses a pack that does not show every
// message whole and once, or that leaves no room for the largest message.
func MeasureMessageFraming(ctx context.Context, registry *anchor.Registry, renderer *prompts.InjectRenderer) (workerrecords.MessageFraming, error) {
	render := func(ctx context.Context, id anchor.ID, surface WorkerMessageRecipient, vars map[string]any) (string, error) {
		return registry.RenderInform(ctx, id, anchor.MatchContext{Surface: string(surface)}, renderer, vars)
	}
	page := func(recipient WorkerMessageRecipient) framedPage {
		return framedPage{named: recipient == RecipientCoordinator, render: func(lines []WorkerMessageLine) (string, error) {
			return renderMessageContent(ctx, render, recipient, lines)
		}}
	}
	round := func(charter []map[string]any) framedPage {
		return framedPage{render: func(lines []WorkerMessageLine) (string, error) {
			return renderRoundContent(ctx, render, charter, lines)
		}}
	}
	briefed := round(spawn.CharterRows(api.WorkerTaskCharter{Goal: "goal"}))
	brief, err := briefed.render(nil)
	if err != nil {
		return workerrecords.MessageFraming{}, fmt.Errorf("worker round brief: %w", err)
	}
	briefed.around = len(brief)

	var out workerrecords.MessageFraming
	for _, m := range []struct {
		name  string
		page  framedPage
		bound int
		into  *workerrecords.PageFraming
	}{
		{"coordinator message page", page(RecipientCoordinator), workerrecords.MaxHistoryPageBytes, &out.Coordinator},
		{"worker message page", page(RecipientWorker), workerrecords.MaxHistoryPageBytes, &out.Worker},
		{"round instructions", round(nil), workerrecords.MaxFrameInstructionBytes, &out.Round},
		{"round instructions after a brief", briefed, workerrecords.MaxFrameInstructionBytes, &out.Round},
	} {
		framing, err := m.page.measure()
		if err != nil {
			return workerrecords.MessageFraming{}, fmt.Errorf("%s: %w", m.name, err)
		}
		largest := workerrecords.MaxMessageBodyBytes
		if m.page.named {
			largest += workerrecords.MaxNameBytes
		}
		if size := framing.Bytes(largest); size > m.bound {
			return workerrecords.MessageFraming{}, fmt.Errorf("%s: the largest message takes %d bytes as framed, above the page's %d", m.name, size, m.bound)
		}
		m.into.Page = max(m.into.Page, framing.Page)
		m.into.Message = max(m.into.Message, framing.Message)
	}
	return out, nil
}

// framedPage is one page the pack writes messages on. around is what the page
// holds besides them.
type framedPage struct {
	named  bool
	around int
	render func(lines []WorkerMessageLine) (string, error)
}

// measure takes the widest framing over every form a message has, then checks
// that a full page of mixed forms stays within it.
func (p framedPage) measure() (workerrecords.PageFraming, error) {
	forms := messageForms()
	var out workerrecords.PageFraming
	first := 0
	for _, form := range forms {
		one, err := p.framing(form)
		if err != nil {
			return out, err
		}
		two, err := p.framing(form, form)
		if err != nil {
			return out, err
		}
		first = max(first, one)
		out.Message = max(out.Message, two-one)
	}
	out.Page = max(0, first-out.Message)

	full := make([]messageForm, workerrecords.MaxPageMessages)
	for i := range full {
		full[i] = forms[i%len(forms)]
	}
	words, err := p.framing(full...)
	if err != nil {
		return out, err
	}
	if limit := out.Page + len(full)*out.Message; words > limit {
		return out, fmt.Errorf("a page of %d messages is framed by %d bytes, above the %d its messages account for", len(full), words, limit)
	}
	return out, nil
}

// messageForm is which optional values a message carries.
type messageForm struct {
	reply, needsReply, body, artifact bool
}

func messageForms() []messageForm {
	var out []messageForm
	for _, reply := range []bool{false, true} {
		for _, needsReply := range []bool{false, true} {
			out = append(out,
				messageForm{reply, needsReply, true, false},
				messageForm{reply, needsReply, false, true},
				messageForm{reply, needsReply, true, true})
		}
	}
	return out
}

// framing renders one message per form and returns the bytes that are not the
// messages' own text or a worker's name. Numbers have the most digits they can.
func (p framedPage) framing(forms ...messageForm) (int, error) {
	lines := make([]WorkerMessageLine, len(forms))
	own := 0
	for i, form := range forms {
		line := WorkerMessageLine{Worker: fmt.Sprintf("worker-%d-name", i), Seq: math.MaxInt64 - int64(2*i), NeedsReply: form.needsReply}
		if form.reply {
			line.ReplyToSeq = line.Seq - 1
		}
		if form.body {
			line.Body = fmt.Sprintf("message %d text\n\n{{ message.number }} {%% endfor %%} <&> \"é\"", i)
		}
		if form.artifact {
			line.ArtifactRef = fmt.Sprintf("artifacts/%d/{{ message.artifact }}.md", i)
		}
		own += len(line.Body) + len(line.ArtifactRef)
		if p.named {
			own += len(line.Worker)
		}
		lines[i] = line
	}
	out, err := p.render(lines)
	if err != nil {
		return 0, err
	}
	for _, line := range lines {
		values := []string{line.Body, line.ArtifactRef, fmt.Sprint(line.Seq)}
		if line.ReplyToSeq > 0 {
			values = append(values, fmt.Sprint(line.ReplyToSeq))
		}
		if p.named {
			values = append(values, line.Worker)
		}
		for _, value := range values {
			if n := strings.Count(out, value); value != "" && n != 1 {
				return 0, fmt.Errorf("message value %q is shown %d times, not once", value, n)
			}
		}
	}
	return len(out) - own - p.around, nil
}
