package command

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type hostOriginSpan struct{ start, end int64 }

type hostOriginWriter interface {
	WriteHost([]byte) (int, error)
}

// programStream stages a top-level stream privately until its screened snapshot
// enters the existing output retention lifecycle. Pipe bytes never enter it.
type programStream struct {
	mu        sync.Mutex
	follower  io.Writer
	limit     int64
	size      int64
	spool     *scratch.ByteSpool
	room      *tooloutput.Room
	ctx       context.Context
	truncated bool
	mappings  *commandprogram.MappingBuffer
	hostSpans []hostOriginSpan
	// wrote is told after each write.
	wrote func()
	// public keeps the program's marks out of what a person or model reads.
	public commandprogram.PublicText
}

func newProgramStream(ctx context.Context, limit int64, admission tooloutput.SpillAdmission, memory *toolcontract.ProgramMemory) *programStream {
	return &programStream{ctx: ctx, limit: limit, room: tooloutput.NewSpillRoom(ctx, admission), mappings: commandprogram.NewMappingBuffer(ctx, memory)}
}

func (r *ProgramRuntime) newProgramStreams(ctx context.Context, run *programRun) (*programStream, *programStream) {
	outputLimit := programSpillLimit(run)
	admission := r.sessionResources(run.tc.Identity.SessionID)
	stdout, stderr := newProgramStream(ctx, outputLimit, admission, run.memory), newProgramStream(ctx, outputLimit, admission, run.memory)
	stdout.public.Marks, stderr.public.Marks = run.marks, run.marks
	return stdout, stderr
}

// programSpillLimit is the catalog's bound on one retained program stream.
func programSpillLimit(run *programRun) int64 { return languageSpillLimit(run.catalog.Language) }

func languageSpillLimit(language toolcontract.LanguageSpecification) int64 {
	var maximum int64
	for _, limit := range language.Limits {
		if limit.ID == "spill_bytes" {
			maximum = limit.Maximum
		}
	}
	return maximum
}

func (s *programStream) Write(p []byte) (int, error) {
	n, _, err := s.WriteLocated(p)
	return n, err
}

func (s *programStream) WriteHost(p []byte) (int, error) {
	n, _, err := s.writeLocatedWithOrigin(p, true)
	return n, err
}

func (s *programStream) MappingAdmission() (context.Context, *toolcontract.ProgramMemory) {
	return s.mappings.Admission()
}

func (s *programStream) WriteLocated(p []byte) (int, int64, error) {
	return s.writeLocatedWithOrigin(p, false)
}

func (s *programStream) writeLocatedWithOrigin(p []byte, hostOrigin bool) (int, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) == 0 {
		return 0, s.size, nil
	}
	if err := s.ctx.Err(); err != nil {
		s.truncated = true
		return 0, s.size, err
	}
	if int64(len(p)) > s.limit-s.size {
		s.truncated = true
		limit := &commandprogram.StreamLimitError{Limit: "spill_bytes", Maximum: s.limit, Observed: s.size + int64(len(p))}
		return 0, s.size, errors.Join(limit, &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"limit_id": "spill_bytes", "resource_unit": "bytes", "maximum": limit.Maximum, "observed": limit.Observed}})
	}
	if err := s.room.Grow(s.size + int64(len(p))); err != nil {
		s.truncated = true
		var limit *toolcontract.ProgramMemoryLimitError
		if errors.As(err, &limit) {
			err = errors.Join(err, &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"limit_id": limit.LimitID, "resource_unit": "bytes", "maximum": limit.Maximum, "observed": limit.Observed}})
		}
		return 0, s.size, err
	}
	if s.spool == nil {
		spool, err := scratch.NewByteSpool()
		if err != nil {
			s.truncated = true
			return 0, s.size, err
		}
		s.spool = spool
	}
	start := s.size
	// Offsets count a mark as the reference it becomes: both are equally long.
	text, n := s.public.Next(p), len(p)
	written, err := s.spool.Write(text)
	if err != nil {
		n = min(written, n)
	}
	s.size += int64(n)
	if hostOrigin && n > 0 {
		s.hostSpans = append(s.hostSpans, hostOriginSpan{start: start, end: start + int64(n)})
	}
	if s.wrote != nil {
		s.wrote()
	}
	if s.follower != nil && written > 0 {
		var followErr error
		if hostOrigin {
			if hw, ok := s.follower.(hostOriginWriter); ok {
				_, followErr = hw.WriteHost(text[:written])
			} else {
				_, followErr = s.follower.Write(text[:written])
			}
		} else {
			_, followErr = s.follower.Write(text[:written])
		}
		err = errors.Join(err, followErr)
	}
	if err != nil {
		s.truncated = true
	}
	return n, start, err
}

func (s *programStream) snapshotInput() (io.Reader, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.spool == nil {
		return strings.NewReader(""), 0, nil
	}
	reader, err := s.spool.Reader()
	if rest := s.public.Rest(); err == nil && len(rest) > 0 {
		return io.MultiReader(reader, bytes.NewReader(rest)), s.size, nil
	}
	return reader, s.size, err
}

// wasCut reports whether the program wrote more than the stream holds.
func (s *programStream) wasCut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.truncated
}

func (s *programStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if rest := s.public.Rest(); s.follower != nil && len(rest) > 0 {
		_, err = s.follower.Write(rest)
	}
	if s.spool != nil {
		err = errors.Join(err, s.spool.Close())
		s.spool = nil
	}
	s.room.Close()
	s.mappings.Close()
	return err
}

func (s *programStream) Len() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.size
}

func (s *programStream) snapshotMappings(ctx context.Context, length int64) (*commandprogram.MappingLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mappings.Snapshot(ctx, length)
}

func (s *programStream) RecordSourceMapping(m toolcontract.StreamSourceMapping) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mappings.Append(m)
	return nil
}
