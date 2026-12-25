package httpio

// Blockers of a session_not_idle refusal; without one, the chat's own turn is running.
// The user notice of that code words each.
const (
	// BlockerActiveWork is a command, terminal or worker still at work.
	BlockerActiveWork = "active_work"
	// BlockerBoundElsewhere is another chat that uses the worktree.
	BlockerBoundElsewhere = "bound_elsewhere"
	// BlockerOwnWorktree is the asking chat's own worktree.
	BlockerOwnWorktree = "own_worktree"
)
