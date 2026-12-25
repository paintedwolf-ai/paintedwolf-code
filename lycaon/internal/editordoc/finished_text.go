package editordoc

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/textfile"
)

// fileText is the text a save writes, with the representation it has there.
type fileText struct {
	content, encoding, eol string
	// guessed says that the ending of an unchanged line could not be told.
	guessed bool
}

func (t fileText) bytes() ([]byte, error) {
	return textfile.EncodeBounded(t.content, t.encoding, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
}

// documentFileText is draft in the document's own representation.
func (s *Service) documentFileText(ctx context.Context, d *Document, draft string, preimage []byte) (fileText, error) {
	content, guessed, err := s.serializeDocumentContent(ctx, d, draft, preimage)
	return fileText{content: content, encoding: d.Encoding, eol: d.EOL, guessed: guessed}, err
}

// draftFileText is d's text as a file. A save writes the same, except over a
// file that changed: that is refused, and the text is still read, with one ending.
func (s *Service) draftFileText(ctx context.Context, d *Document) (fileText, error) {
	if d.Diverged {
		return fileText{content: textfile.SerializeEOL(d.Draft, d.EOL), encoding: d.Encoding, eol: d.EOL}, nil
	}
	return s.documentFileText(ctx, d, d.Draft, nil)
}

// DraftFile is a document with its text as a file. Content is the
// text of Bytes, line endings included.
type DraftFile struct {
	Document *Document
	Content  string
	Bytes    []byte
}

// DraftFile reads one revision and its file together. Zero is the present one.
// An earlier one conflicts once the file with its mixed line endings is replaced.
func (a *AgentService) DraftFile(ctx context.Context, projectID, documentID string, revision int64) (*DraftFile, error) {
	s := a.s
	s.ops.RLock()
	defer s.ops.RUnlock()
	unlock := s.docLocks.lock(documentLockKey(documentID))
	defer unlock()
	d, err := s.checked(ctx, documentID, projectID)
	if err != nil {
		return nil, err
	}
	if revision > 0 {
		if d, err = s.pinRevision(ctx, d, revision); err != nil {
			return nil, err
		}
	}
	file, err := s.draftFileText(ctx, d)
	if errors.Is(err, projectsource.ErrSourceWriteConflict) {
		return nil, ErrRevisionConflict
	}
	if err != nil {
		return nil, err
	}
	raw, err := file.bytes()
	if err != nil {
		return nil, err
	}
	return &DraftFile{Document: d, Content: file.content, Bytes: raw}, nil
}

// agentFileText is the file an agent edit leaves when it lands as draft. An
// edit that states a finished file decides encoding and line endings; text
// typed since then joins it with the line endings around it.
func (s *Service) agentFileText(ctx context.Context, d *Document, draft string, in AgentEdit, preimage []byte) (fileText, error) {
	if in.Encoding == "" {
		return s.documentFileText(ctx, d, draft, preimage)
	}
	content, eol, guessed := textfile.WithLineEndingsOf(in.Content, draft)
	return fileText{content: content, encoding: in.Encoding, eol: eol, guessed: guessed}, nil
}
