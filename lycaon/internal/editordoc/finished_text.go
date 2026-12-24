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

// DraftFile is the file a save of the document at revision writes. Once the
// file that held its mixed line endings changed or is gone, the text has the
// document's one ending.
func (a *AgentService) DraftFile(ctx context.Context, projectID, documentID string, revision int64) ([]byte, error) {
	s := a.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(documentID))
	defer unlock()
	d, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	if d.Revision != revision {
		return nil, ErrRevisionConflict
	}
	file, err := s.documentFileText(ctx, d, d.Draft, nil)
	if errors.Is(err, projectsource.ErrSourceWriteConflict) {
		if !d.Diverged && !d.Absent {
			return nil, ErrRevisionConflict
		}
		file.content, err = textfile.SerializeEOL(d.Draft, d.EOL), nil
	}
	if err != nil {
		return nil, err
	}
	return file.bytes()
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
