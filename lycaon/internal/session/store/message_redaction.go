package store

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// MessageRedactor screens one transcript row for storage.
type MessageRedactor func(ctx context.Context, msg api.Message) (api.Message, bool)

// TextRedactor prepares one screening pass over loose text under the same
// policy. The pass keeps every line break of its input.
type TextRedactor func(ctx context.Context) func(text string) string

type messageRedactorRegistration struct {
	fn   MessageRedactor
	text TextRedactor
}

var messageRedactorMu sync.Mutex
var activeMessageRedactor *messageRedactorRegistration

// SetMessageRedactor installs screening of messages and recorded results until
// its owner releases it.
func SetMessageRedactor(fn MessageRedactor, text TextRedactor) func() {
	registration := &messageRedactorRegistration{fn: fn, text: text}
	messageRedactorMu.Lock()
	activeMessageRedactor = registration
	messageRedactorMu.Unlock()
	return func() {
		messageRedactorMu.Lock()
		defer messageRedactorMu.Unlock()
		if activeMessageRedactor == registration {
			activeMessageRedactor = nil
		}
		registration.fn, registration.text = nil, nil
	}
}

// screenMessageForStore applies the configured policy to one row.
func screenMessageForStore(ctx context.Context, msg api.Message) api.Message {
	messageRedactorMu.Lock()
	var fn MessageRedactor
	if activeMessageRedactor != nil {
		fn = activeMessageRedactor.fn
	}
	messageRedactorMu.Unlock()
	if fn == nil {
		return msg
	}
	screened, _ := fn(ctx, msg)
	return screened
}

// textRedactorForStore starts a pass with the configured policy, or returns nil
// when none is installed.
func textRedactorForStore(ctx context.Context) func(string) string {
	messageRedactorMu.Lock()
	var prepare TextRedactor
	if activeMessageRedactor != nil {
		prepare = activeMessageRedactor.text
	}
	messageRedactorMu.Unlock()
	if prepare == nil {
		return nil
	}
	return prepare(ctx)
}

// screenMessagesForStore screens a batch in place for later publication.
func screenMessagesForStore(ctx context.Context, msgs []api.Message) {
	for i := range msgs {
		msgs[i] = screenMessageForStore(ctx, msgs[i])
	}
}

func messageScreenContext(ctx context.Context, projectID, sessionID string) context.Context {
	attr := secretmatch.AskAttributionFrom(ctx)
	attr.ProjectID = projectID
	attr.SessionID = sessionID
	return secretmatch.WithAskAttribution(ctx, attr)
}

// evidenceText is everything a stored record repeats from its result.
type evidenceText struct {
	Path, URL string
	Index     storedLineRangesPayload
	// body is screened as one text because a value may span its lines.
	body []string
}

func screenedEvidenceText(ctx context.Context, projectID, sessionID string, rec evidence.Record) evidenceText {
	text := evidenceText{Path: rec.Path, URL: rec.URL, Index: evidenceLineRanges(rec), body: rec.Body}
	redact := textRedactorForStore(messageScreenContext(ctx, projectID, sessionID))
	if redact == nil {
		return text
	}
	screened, _ := text.screen(redact)
	return screened
}

// evidenceScreen applies one pass to each string and notes whether any changed.
type evidenceScreen struct {
	redact  func(string) string
	changed bool
}

func (s *evidenceScreen) Text(_, _, value string) string {
	out := s.redact(value)
	s.changed = s.changed || out != value
	return out
}

func (*evidenceScreen) Whole(string, []string) bool { return false }

// lines screens consecutive lines together and returns as many.
func (s *evidenceScreen) lines(lines []string) []string {
	rest := strings.Split(s.Text("", "", strings.Join(lines, "\n")), "\n")
	out := make([]string, len(lines))
	for i, line := range lines {
		n := strings.Count(line, "\n") + 1
		out[i], rest = strings.Join(rest[:n], "\n"), rest[n:]
	}
	return out
}

func (t evidenceText) screen(redact func(string) string) (evidenceText, bool) {
	pass := &evidenceScreen{redact: redact}
	out := api.MapText(t, "", pass)
	if len(t.body) > 0 {
		body := make([]string, len(t.body))
		for i, part := range t.body {
			body[i] = evidence.ScreenProgramText(part, func(text string) string { return pass.Text("", "", text) })
		}
		out.body = pass.lines(body)
	}
	if len(out.Index.GrepLines) > 0 {
		matches := make(map[string]map[int]string, len(out.Index.GrepLines))
		for path, byLine := range out.Index.GrepLines {
			numbers := slices.Sorted(maps.Keys(byLine))
			found := make([]string, len(numbers))
			for i, number := range numbers {
				found[i] = byLine[number]
			}
			matches[path] = make(map[int]string, len(numbers))
			for i, line := range pass.lines(found) {
				matches[path][numbers[i]] = line
			}
		}
		out.Index.GrepLines = matches
	}
	return out, pass.changed
}
