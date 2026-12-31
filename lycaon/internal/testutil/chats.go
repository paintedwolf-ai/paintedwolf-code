package testutil

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// StandaloneChats models a store where every session is a top-level chat.
// Worker tests must supply the child's actual chat association instead.
type StandaloneChats struct{}

func (StandaloneChats) Get(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, RootSessionID: id}, nil
}
