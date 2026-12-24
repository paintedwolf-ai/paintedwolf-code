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

// draftFileText is the text a save of d writes. Once the file that held its
// mixed line endings changed or is gone, the text has the document's one ending.
func (s *Service) draftFileText(ctx context.Context, d *Document) (fileText, error) {
	file, err := s.documentFileText(ctx, d, d.Draft, nil)
	if errors.Is(err, projectsource.ErrSourceWriteConflict) {
		file.content, err = textfile.SerializeEOL(d.Draft, d.EOL), nil
	}
	return file, err
}

// DraftSHA256 hashes the file a save of d writes, or reuses the clean file's hash.
func (a *AgentService) DraftSHA256(ctx context.Context, d *Document) (string, error) {
	if !d.Dirty {
		return d.BaseSHA256, nil
	}
	file, err := a.s.draftFileText(ctx, d)
	if err != nil {
		return "", err
	}
	raw, err := file.bytes()
	return textfile.SHA256(raw), err
}

// DraftFile is a document with the file a save of it writes. Content is the
// text of Bytes, line endings included.
type DraftFile struct {
	Document *Document
	Content  string
	Bytes    []byte
}

// DraftFile reads one revision and its file together. Zero is the present one.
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
	content, eol := textfile.WithLineEndingsOf(in.Content, draft)
	return fileText{content: content, encoding: in.Encoding, eol: eol}, nil
}
