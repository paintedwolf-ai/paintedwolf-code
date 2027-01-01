package compaction

import "context"

// CompactOversizedChunksOnly runs the message-shortening step of Compact alone.
func (c *SimpleCompactor) CompactOversizedChunksOnly(ctx context.Context, info SessionInfo, messages []ContextMessage) ([]ContextMessage, int) {
	if !c.cfg.Enabled {
		return messages, 0
	}
	return c.compactOversizedChunks(withCompactionSession(ctx, info), info, append([]ContextMessage(nil), messages...), 0)
}
