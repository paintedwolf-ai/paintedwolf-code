package logview

import (
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/debugpaths"
)

// LiveFollow turns the newest capture into one live event stream. Each capture
// file keeps its own position for the life of the follow: a capture switch that
// leaves a redirected file in place neither replays nor skips it, and a file
// that appears later in the same capture takes over from its first line.
//
// The files in use when following begins start at their end; every file that
// appears afterwards is new and is read from its start.
type LiveFollow struct {
	llm      map[string]streamCursor[LLMRecord]
	sessions map[string]streamCursor[SessionRecord]
	capture  *Capture
}

// streamCursor pairs a file's position with the engine that knows which of its
// events were already shown.
type streamCursor[T any] struct {
	engine *FollowEngine
	tail   *Tailer[T]
}

// NewLiveFollow begins following now. The capture may not exist yet.
func NewLiveFollow() *LiveFollow {
	f := &LiveFollow{
		llm:      map[string]streamCursor[LLMRecord]{},
		sessions: map[string]streamCursor[SessionRecord]{},
	}
	// A redirect can become the effective file later, with rows that predate this follow.
	f.startAtEnd(debugpaths.FilePath(debugpaths.KindLLM), debugpaths.FilePath(debugpaths.KindSessions))
	if newest, err := NewestCapture(); err == nil {
		f.startAtEnd(newest.LLMPath, newest.SessionsPath)
		f.capture = newest
	}
	return f
}

// Capture is the capture being followed, or nil while none exists.
func (f *LiveFollow) Capture() *Capture { return f.capture }

func (f *LiveFollow) startAtEnd(llmPath, sessionsPath string) {
	engine, llm, sessions := AttachFollow(llmPath, sessionsPath, DefaultPrimeBytes)
	if _, known := f.llm[llmPath]; !known {
		f.llm[llmPath] = streamCursor[LLMRecord]{engine: engine, tail: llm}
	}
	if _, known := f.sessions[sessionsPath]; !known {
		f.sessions[sessionsPath] = streamCursor[SessionRecord]{engine: engine, tail: sessions}
	}
}

// Refresh moves to the newest capture and its effective files, and reports
// whether the capture directory changed. Without any capture it keeps the
// current one.
func (f *LiveFollow) Refresh() bool {
	newest, err := NewestCapture()
	if err != nil {
		return false
	}
	switched := f.capture == nil || f.capture.Dir != newest.Dir
	f.capture = newest
	return switched
}

// Poll returns the events recorded since the previous Poll, oldest first.
func (f *LiveFollow) Poll() []Event {
	if f.capture == nil {
		return nil
	}
	var events []Event
	sessions := cursorFor(f.sessions, f.capture.SessionsPath)
	if recs, err := sessions.tail.Poll(); err == nil {
		events = append(events, sessions.engine.SessionEvents(recs)...)
	}
	llm := cursorFor(f.llm, f.capture.LLMPath)
	if recs, err := llm.tail.Poll(); err == nil {
		events = append(events, llm.engine.LLMEvents(recs)...)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Time.Before(events[j].Time) })
	return events
}

// cursorFor returns the position kept for path, or starts a new file at byte 0
// with an engine that emits everything in it.
func cursorFor[T any](cursors map[string]streamCursor[T], path string) streamCursor[T] {
	cursor, known := cursors[path]
	if !known {
		cursor = streamCursor[T]{engine: NewFollowEngine(), tail: NewTailer[T](path, true)}
		cursor.engine.PrimeLLM(nil, true, time.Time{})
		cursors[path] = cursor
	}
	return cursor
}
