package tree

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type Reader interface {
	Get(context.Context, string) (*api.Session, error)
}

// RootID uses the last known parent when the rest of the chain is unavailable.
func RootID(ctx context.Context, store Reader, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if store == nil || sessionID == "" {
		return sessionID
	}
	root, _ := ResolveRoot(ctx, store, sessionID)
	return root
}

// ResolveRoot reports incomplete ancestry to callers identifying a record store.
func ResolveRoot(ctx context.Context, store Reader, sessionID string) (string, error) {
	for range 64 {
		sess, err := store.Get(ctx, sessionID)
		if err != nil {
			return sessionID, err
		}
		if sess == nil {
			return sessionID, errors.New("missing session in parent chain")
		}
		parent := strings.TrimSpace(sess.ParentSessionID)
		if parent == "" {
			return sessionID, nil
		}
		sessionID = parent
	}
	return sessionID, errors.New("session ancestry exceeds traversal limit")
}
