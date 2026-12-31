package editordoc

import (
	"context"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

type AgentPreview struct {
	Before                  *Document
	After                   string
	AfterSHA256             string
	BeforeBytes, AfterBytes int64
	// Accepted reports that the document already holds this operation's edit;
	// applying it again returns that result, so there is nothing to preview.
	Accepted bool
}

// PreviewAgentEdits resolves the complete edit set against one accepted head per
// document. Acceptance fences these revisions after prepared-content review.
func (a *AgentService) PreviewAgentEdits(ctx context.Context, inputs []AgentEdit) ([]AgentPreview, error) {
	s := a.s
	keys, err := agentBatchKeys(inputs)
	if err != nil {
		return nil, err
	}
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.lockDocuments(keys)
	defer unlock()
	out := make([]AgentPreview, len(inputs))
	for i, in := range inputs {
		d, err := s.checked(ctx, in.DocumentID, in.ProjectID)
		if err != nil {
			return nil, err
		}
		accepted, err := s.acceptedAgentEdit(ctx, d, in)
		if err != nil {
			return nil, err
		}
		if accepted {
			out[i] = AgentPreview{Before: d, Accepted: true}
			continue
		}
		if err := s.admitExecutionPin(ctx, d, in); err != nil {
			return nil, err
		}
		plan, err := s.planAgentEdit(ctx, d, in)
		if err != nil {
			return nil, err
		}
		limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
		beforeContent, err := s.serializeDocumentContent(ctx, d, d.Draft, nil)
		if err != nil {
			return nil, err
		}
		before, err := textfile.EncodeBounded(beforeContent, d.Encoding, limits)
		if err != nil {
			return nil, err
		}
		afterEncoding := d.Encoding
		if in.Encoding != "" {
			afterEncoding = in.Encoding
		}
		var afterContent string
		if in.EOL != "" {
			afterContent = textfile.SerializeEOL(plan.content, in.EOL)
		} else {
			afterContent, err = s.serializeDocumentContent(ctx, d, plan.content, nil)
			if err != nil {
				return nil, err
			}
		}
		after, err := textfile.EncodeBounded(afterContent, afterEncoding, limits)
		if err != nil {
			return nil, err
		}
		out[i] = AgentPreview{Before: d, After: plan.content, AfterSHA256: textfile.SHA256(after), BeforeBytes: int64(len(before)), AfterBytes: int64(len(after))}
	}
	return out, nil
}
