package tree

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type Reader interface {
	Get(context.Context, string) (*api.Session, error)
}

// Root names the chat a loaded session belongs to. The store writes it once
// with the session and never changes it.
func Root(sess *api.Session) string {
	if sess == nil {
		return ""
	}
	if root := strings.TrimSpace(sess.RootSessionID); root != "" || strings.TrimSpace(sess.ParentSessionID) != "" {
		return root
	}
	return strings.TrimSpace(sess.ID)
}

// RootOf names the chat a session belongs to. A failed read names none: the
// caller holds what it was about to do.
func RootOf(ctx context.Context, store Reader, sessionID string) (string, error) {
	sess, err := store.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return "", fmt.Errorf("read the chat of session %s: %w", sessionID, err)
	}
	root := Root(sess)
	if root == "" {
		return "", fmt.Errorf("session %s names no chat", sessionID)
	}
	return root, nil
}

// RootID resolves a parent chain with a cycle bound.
func RootID(ctx context.Context, store Reader, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if store == nil {
		return sessionID
	}
	for i := 0; sessionID != "" && i < 64; i++ {
		sess, err := store.Get(ctx, sessionID)
		if err != nil || sess == nil {
			return sessionID
		}
		parent := strings.TrimSpace(sess.ParentSessionID)
		if parent == "" {
			return sessionID
		}
		sessionID = parent
	}
	return sessionID
}
