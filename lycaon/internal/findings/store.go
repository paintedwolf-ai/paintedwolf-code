package findings

import (
	"context"
	"strings"
	"time"
)

// SummaryMaxChars bounds a finding's summary, which its readers see first.
const SummaryMaxChars = 320

// BodyMaxBytes bounds a finding's retained detail.
const BodyMaxBytes = 8192

// Finding is one note a worker shared, keyed by root session.
type Finding struct {
	ID      int64
	Summary string
	Ref     string
	HasBody bool
	// Body is empty unless the query asked for it.
	Body string
	TS   time.Time
}

// Store records worker findings keyed by root session.
type Store interface {
	// Append reports whether it inserted a new finding.
	Append(ctx context.Context, sessionID, agent, summary, ref, body string) (bool, error)
	Shared(ctx context.Context, query SharedQuery) ([]Shared, error)
}

func normalizeFindingFields(agent, summary, ref string) (string, string, string) {
	return strings.TrimSpace(agent), strings.TrimSpace(summary), strings.TrimSpace(ref)
}
