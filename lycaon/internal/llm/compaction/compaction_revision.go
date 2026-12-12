package compaction

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/messageview"
)

// compactionRevision keys memoized attempts and projections to the current summary and projection semantics.
const compactionRevision = 7

func (c *SimpleCompactor) summaryRevision(ctx context.Context) (string, error) {
	if revision, ok := c.summary.(interface {
		SummaryRevision(context.Context) (string, error)
	}); ok {
		return revision.SummaryRevision(ctx)
	}
	return "local", nil
}

func (c *SimpleCompactor) sessionRevision(ctx context.Context, info SessionInfo, messages []ContextMessage) (string, error) {
	prompt, err := guidance.RenderCompactionSystemPrompt(ctx, guidance.CompactionSessionSummarySystemRef)
	if err != nil {
		return "", err
	}
	revItems := []messageview.ContinuationSummaryItem{{Text: "revision"}}
	record, err := renderContinuation(ctx, compactionSummary{Facts: revItems, Completed: revItems, Reacquire: revItems}, compactedSources(messages, nil), info.RecallAvailable, nil, 0, false)
	if err != nil {
		return "", err
	}
	model, err := c.summaryRevision(ctx)
	if err != nil {
		return "", err
	}
	info.Attempts, info.ChunkProjections = nil, nil
	info.CompactionGeneration = 0
	info.WorkingSetStartOrd = 0
	return RevisionDigest(struct {
		Version                                                        int
		Messages                                                       []ContextMessage
		Policy                                                         CompactionConfig
		Info                                                           SessionInfo
		Synthesis                                                      bool
		Prompt, Record, SummaryModel, Input, Encoding, AuthorityNotice string
	}{compactionRevision, messages, c.cfg, info, c.summary != nil, prompt, record, model, "covered_prefix", modelinfo.DefaultModelContextWindows().TextEncoding(info.Model), transcript.ContentAuthorityNotice(transcript.AudienceUtility)})
}

// AttemptRevision identifies the policy and summarizer that decide an automatic
// attempt's outcome, without any source rows.
func AttemptRevision(ctx context.Context, c *SimpleCompactor, info SessionInfo) (string, error) {
	ctx = withCompactionSession(ctx, info)
	prompt, err := guidance.RenderCompactionSystemPrompt(ctx, guidance.CompactionSessionSummarySystemRef)
	if err != nil {
		return "", err
	}
	model, err := c.summaryRevision(ctx)
	if err != nil {
		return "", err
	}
	return RevisionDigest(struct {
		Version              int
		Policy               CompactionConfig
		Synthesis            bool
		Prompt, SummaryModel string
	}{compactionRevision, c.cfg, c.summary != nil, prompt, model})
}

// RevisionDigest hashes the JSON form of a revision identity.
func RevisionDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
