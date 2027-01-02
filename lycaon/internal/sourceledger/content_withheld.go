package sourceledger

import (
	"context"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
)

// SetContentWithheld installs the rule for paths whose bytes history never
// retains. Their versions record identity and size with content not captured.
// An error records nothing, so a later observation finds the change again.
func (s *Store) SetContentWithheld(fn func(ctx context.Context, projectID, rootID, rel string) (bool, error)) {
	s.withheld = fn
}

func (s *Store) contentWithheld(ctx context.Context, projectID, rootID, rel string) (bool, error) {
	if s == nil || s.withheld == nil || rootID == "" || rel == "" {
		return false, nil
	}
	return s.withheld(ctx, projectID, rootID, rel)
}

// prepareContentAt stores content for a path unless its bytes are withheld.
func (s *Store) prepareContentAt(ctx context.Context, projectID, rootID, rel, sha string, content []byte, kind string) (*db.UpsertSourceBlobObjectParams, error) {
	withheld, err := s.contentWithheld(ctx, projectID, rootID, rel)
	if err != nil {
		return nil, err
	}
	if withheld {
		content = nil
	}
	body, retained := retainedBody(kind, sha, content)
	if !retained {
		return nil, ctx.Err()
	}
	stored, err := s.Content.PutMany(ctx, []sourceblob.Body{body})
	if err != nil {
		return nil, err
	}
	return objectParams(body, stored[0]), ctx.Err()
}
