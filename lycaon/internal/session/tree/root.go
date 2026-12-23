package tree

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type Reader interface {
	Get(context.Context, string) (*api.Session, error)
}

// RootID resolves a parent chain with a cycle bound.
func RootID(ctx context.Context, store Reader, sessionID string) string {
	root, _ := ReadRootID(ctx, store, sessionID)
	return root
}

// ReadRootID is RootID for a reader that must tell a failed read from a root.
// With an error it returns the last session it reached.
func ReadRootID(ctx context.Context, store Reader, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if store == nil {
		return sessionID, nil
	}
	for i := 0; sessionID != "" && i < 64; i++ {
		sess, err := store.Get(ctx, sessionID)
		if err != nil {
			return sessionID, err
		}
		if sess == nil {
			return sessionID, nil
		}
		parent := strings.TrimSpace(sess.ParentSessionID)
		if parent == "" {
			return sessionID, nil
		}
		sessionID = parent
	}
	return sessionID, nil
}
