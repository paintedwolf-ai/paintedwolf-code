package tree

import (
	"context"
	"errors"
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

// ErrChatRead identifies a failed session lookup before admission.
var ErrChatRead = errors.New("read the chat of a session")

// RootOf names the chat a session belongs to. A failed read names none: the
// caller holds what it was about to do.
func RootOf(ctx context.Context, store Reader, sessionID string) (string, error) {
	sess, err := store.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return "", fmt.Errorf("%w %s: %w", ErrChatRead, sessionID, err)
	}
	root := Root(sess)
	if root == "" {
		return "", fmt.Errorf("session %s names no chat", sessionID)
	}
	return root, nil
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
