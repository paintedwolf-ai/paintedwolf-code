package findings

import (
	"context"
	"errors"
	"strings"
	"time"
)

// SummaryMaxChars bounds automatic peer announcements.
const SummaryMaxChars = 320

// BodyMaxBytes bounds retained detail, read through shared_findings.
const BodyMaxBytes = 8192

// DefaultListCap is the default max findings returned for worklog projection.
const DefaultListCap = 20

const findingsPageSize = 200

var ErrNotFound = errors.New("finding not found")

// Finding is one cross-worker note keyed by root session.
type Finding struct {
	HasBody bool
	ID      int64
	Agent   string
	Body    string
	Summary string
	Ref     string
	TS      time.Time
}

// Store records worker findings keyed by root session.
type Store interface {
	// Append reports whether it inserted a new finding.
	Append(context.Context, string, string, string, string, string) (bool, error)
	Delivery(context.Context, string) (Delivery, error)
	CommitDelivery(context.Context, string, string, Delivery) error
	Get(context.Context, string, int64) (Finding, error)
	Recent(context.Context, string, string, int64, int, time.Time) ([]Finding, int64, error)
	List(context.Context, string, int) ([]Finding, error)
}

func normalizeFindingFields(agent, summary, ref string) (string, string, string) {
	return strings.TrimSpace(agent), strings.TrimSpace(summary), strings.TrimSpace(ref)
}

// Delivery retains the bounded peer context used by a successful model request.
type Delivery struct {
	Cursor int64
	Notes  []Finding
}

// SessionNamesPath reports whether any finding recorded for sessionID names path.
func SessionNamesPath(ctx context.Context, store Store, sessionID, path string) (bool, error) {
	if store == nil {
		return false, nil
	}
	var cursor int64
	for {
		page, next, err := store.Recent(ctx, sessionID, "", cursor, findingsPageSize, time.Time{})
		if err != nil {
			return false, err
		}
		for _, finding := range page {
			if RefNamesPath(finding.Ref, path) {
				return true, nil
			}
		}
		if len(page) < findingsPageSize || next <= cursor {
			return false, nil
		}
		cursor = next
	}
}
