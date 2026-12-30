package testutil

import (
	"context"

	"github.com/lycaon/lycaon/pkg/api"
)

// ChatSession reads any id as a chat the user addresses.
func ChatSession(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id}, nil
}

// WorkerSession reads any id as a worker a coordinator started.
func WorkerSession(_ context.Context, id string) (*api.Session, error) {
	return &api.Session{ID: id, ParentSessionID: id + "-coordinator"}, nil
}
