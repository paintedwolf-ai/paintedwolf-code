package project

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Getter reads one project by id.
type Getter interface {
	Get(ctx context.Context, id string) (*Project, error)
}

// Read keeps a project that is not recorded apart from one that could not be
// read: absence is an answer, a failed read is ErrUnread.
func Read(ctx context.Context, projects Getter, id string) (*Project, bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, false, nil
	}
	p, err := projects.Get(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, false, nil
	case err != nil && ctx.Err() != nil:
		return nil, false, err
	case err != nil:
		return nil, false, fmt.Errorf("%w: %w", ErrUnread, err)
	}
	return p, p != nil, nil
}
