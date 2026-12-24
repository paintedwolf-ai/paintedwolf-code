package editordoc

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

// fileText is the text a save writes, with the representation it has there.
type fileText struct{ content, encoding, eol string }

func (t fileText) bytes() ([]byte, error) {
	return textfile.EncodeBounded(t.content, t.encoding, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
}

// documentFileText is draft in the document's own representation.
func (s *Service) documentFileText(ctx context.Context, d *Document, draft string, preimage []byte) (fileText, error) {
	content, err := s.serializeDocumentContent(ctx, d, draft, preimage)
	return fileText{content: content, encoding: d.Encoding, eol: d.EOL}, err
}

// agentFileText is the file an agent edit leaves when it lands as draft. An
// edit that states a finished file decides encoding and line endings; text
// typed since then joins it with the line endings around it.
func (s *Service) agentFileText(ctx context.Context, d *Document, draft string, in AgentEdit, preimage []byte) (fileText, error) {
	if in.Encoding == "" {
		return s.documentFileText(ctx, d, draft, preimage)
	}
	content, eol, err := textfile.WithLineEndingsOf(in.Content, draft)
	if errors.Is(err, textfile.ErrMixedEOLAlignmentUnresolved) {
		err = projectsource.ErrSourceWriteConflict
	}
	return fileText{content: content, encoding: in.Encoding, eol: eol}, err
}
