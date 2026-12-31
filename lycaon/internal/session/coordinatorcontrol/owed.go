package coordinatorcontrol

import "context"

type Owed struct {
	Unread func(ctx context.Context, sessionID, handle string) (int, error)
}
