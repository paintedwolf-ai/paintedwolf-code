package tools

import (
	"context"
	"sync"
)

// FolderQuestion is what a path rule asks about a folder that a call changes as
// a whole, such as a repository whose own state moves. It stays open until the
// call has worked out its file changes, whose question answers it too.
type FolderQuestion struct {
	mu      sync.Mutex
	settled bool
	ask     func(context.Context) error
}

// NewFolderQuestion leaves ask open for AskAboutFolder.
func NewFolderQuestion(ask func(context.Context) error) *FolderQuestion {
	return &FolderQuestion{ask: ask}
}

// AskAboutFolder asks the question left open about the call's folder, unless
// one of changes asks a person itself. A call asks before its first effect.
func (tc ToolContext) AskAboutFolder(ctx context.Context, changes ...FileChange) error {
	question := tc.Files.FolderQuestion
	if question == nil {
		return nil
	}
	question.mu.Lock()
	defer question.mu.Unlock()
	if question.settled {
		return nil
	}
	for _, change := range changes {
		// The review of a refused change gives its refusal.
		if asks, err := tc.Files.FileChangeAsks(ctx, change); err != nil || asks {
			question.settled = true
			return nil
		}
	}
	if err := question.ask(ctx); err != nil {
		return err
	}
	question.settled = true
	return nil
}
