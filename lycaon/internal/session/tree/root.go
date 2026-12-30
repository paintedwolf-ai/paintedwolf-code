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
	if store == nil || strings.TrimSpace(sessionID) == "" {
		return "", errors.New("chat lookup requires a store and session")
	}
	sess, err := store.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil {
		return "", fmt.Errorf("%w %s: %w", ErrChatRead, sessionID, err)
	}
	return RequireRoot(sess)
}

// RequireRoot rejects an incomplete association before a chat-scoped operation.
func RequireRoot(sess *api.Session) (string, error) {
	root := Root(sess)
	if root == "" {
		return "", errors.New("session names no chat")
	}
	return root, nil
}
