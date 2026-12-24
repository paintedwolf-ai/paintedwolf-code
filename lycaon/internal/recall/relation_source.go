package recall

import (
	"context"
	"strings"
)

// SourceState says whether what a result showed of a file is still what the
// caller finds there.
type SourceState string

const (
	SourceCurrent SourceState = "current"
	// SourceStale: the file has other content now, or is gone.
	SourceStale SourceState = "stale"
	// SourceUnavailable: the file could not be read.
	SourceUnavailable SourceState = "unavailable"
	// SourceUnauthorized: the caller may not read the file.
	SourceUnauthorized SourceState = "unauthorized"
)

// SourceNow is what the caller finds at a place: the digest of the file's bytes,
// or why there is none. It is empty when the file could not be read.
type SourceNow struct {
	SHA256  string
	Missing bool
	Refused bool
}

// SourceReader reads the file at path in one of the caller's folders.
type SourceReader func(ctx context.Context, rootID, path string) (SourceNow, error)

func (n SourceNow) compared(recorded string) SourceState {
	switch {
	case n.Refused:
		return SourceUnauthorized
	case n.Missing:
		return SourceStale
	case n.SHA256 == "":
		return SourceUnavailable
	case n.SHA256 == recorded:
		return SourceCurrent
	default:
		return SourceStale
	}
}

// wholeSource returns the digest of the whole file a result showed a part of,
// and is false when the record has none.
func (o observation) wholeSource() (string, bool) {
	shown := o.details.SourceDelivery
	if shown == nil || o.rootID == "" || !strings.HasPrefix(shown.Source.SourceID, "disk:") {
		return "", false
	}
	return strings.CutPrefix(shown.Source.Revision, "sha256:")
}

// sourceState compares the file with what the result showed of it, by content.
// It is empty when the record cannot answer.
func (r relationReader) sourceState(ctx context.Context, o observation) (SourceState, error) {
	recorded, whole := o.wholeSource()
	if !whole || o.resolution() != resolutionAvailable || r.caller.Source == nil {
		return "", nil
	}
	if o.withheld || o.projectID != r.caller.ProjectID {
		return SourceUnauthorized, nil
	}
	var now SourceNow
	err := r.work.use(ctx, func(facts *statementFacts) error {
		place, known := endpoint{o.path, o.rootID}, false
		if now, known = facts.sources[place]; known {
			return nil
		}
		var err error
		if now, err = r.caller.Source(ctx, o.rootID, o.path); err == nil {
			facts.sources[place] = now
		}
		return err
	})
	return now.compared(recorded), err
}
