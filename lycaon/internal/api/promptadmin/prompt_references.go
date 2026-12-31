package promptadmin

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/promptattach"
	"github.com/lycaon/lycaon/internal/promptattach/format"
	"github.com/lycaon/lycaon/internal/search"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/visual"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *References) ReferenceDeps(ctx context.Context, sess *wire.Session) promptattach.ReferenceDeps {
	// Resolve only on the first path lookup and keep that checkout for the turn.
	resolve := sync.OnceValues(func() (*project.Project, error) {
		if sess == nil || sess.ID == "" || s.SessionQueries == nil {
			return nil, fmt.Errorf("chat checkout unavailable")
		}
		p, err := s.Projects.Get(ctx, strings.TrimSpace(sess.ProjectID))
		if err != nil || p == nil {
			return nil, fmt.Errorf("project not found")
		}
		scope, err := requestscope.ResolveSessionProject(s.SessionQueries, ctx, p, sess.ID)
		return scope.Project, err
	})
	return s.referenceDeps(ctx, sess, resolve)
}

// ReferenceDepsForProject uses the same checkout that authorized the editor selection.
func (s *References) ReferenceDepsForProject(ctx context.Context, sess *wire.Session, p *project.Project) promptattach.ReferenceDeps {
	return s.referenceDeps(ctx, sess, func() (*project.Project, error) { return p, nil })
}

func (s *References) referenceDeps(ctx context.Context, sess *wire.Session, resolve func() (*project.Project, error)) promptattach.ReferenceDeps {
	sessionID := ""
	projectID := ""
	workspaceRootID := ""
	if sess != nil {
		sessionID = sess.ID
		projectID = strings.TrimSpace(sess.ProjectID)
		workspaceRootID = sess.WorkspaceRootID
	}
	lookup := func(id string) (*project.Project, error) {
		p, err := resolve()
		if err != nil {
			return nil, err
		}
		if p == nil || p.ID != projectID || p.ID != strings.TrimSpace(id) {
			return nil, fmt.Errorf("project not found")
		}
		return p, nil
	}
	return promptattach.ReferenceDeps{
		SessionProjectID: projectID,
		WorkspaceRootID:  workspaceRootID,
		MaxImageBytes:    s.Caps.Transport.MaxImage.Int64(),
		ResolvePath: func(refProjectID, rootID, path string) (string, wire.NavigationTarget, error) {
			p, err := lookup(refProjectID)
			if err != nil {
				return "", wire.NavigationTarget{}, err
			}
			return resolveReferencePath(p, rootID, path, workspaceRootID)
		},
		LookupArtifact: func(artifactID string) (string, error) {
			return s.lookupReferenceArtifact(ctx, sessionID, artifactID)
		},
		LookupEvidence: func(refProjectID, sourceRef, hitKind, hitSessionID string) (promptattach.ReferenceEvidence, error) {
			return s.lookupReferenceEvidence(ctx, refProjectID, sourceRef, hitKind, hitSessionID)
		},
		ReadLines: func(refProjectID, rootID, path string, startLine, endLine int) (string, error) {
			p, err := lookup(refProjectID)
			if err != nil {
				return "", err
			}
			return s.readReferenceLines(ctx, p, rootID, path, startLine, endLine)
		},
		ReadImage: func(refProjectID, rootID, path string) ([]byte, string, error) {
			p, err := lookup(refProjectID)
			if err != nil {
				return nil, "", err
			}
			return s.readReferenceImage(p, rootID, path)
		},
	}
}

func (s *References) readReferenceImage(p *project.Project, rootID, path string) ([]byte, string, error) {
	abs, _, err := projectroot.ResolveAbs(p.SourceRoots(), rootID, path)
	if err != nil {
		return nil, "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, "", fmt.Errorf("stat: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("a regular image file is required")
	}
	if info.Size() > s.Caps.Transport.MaxImage.Int64() {
		return nil, "", fmt.Errorf("image exceeds maximum image byte cap")
	}
	peek := make([]byte, format.PeekBytes)
	f, err := fseffect.OpenRead(fseffect.Location{Root: filepath.Dir(abs), Rel: filepath.Base(abs)})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	if !opened.Mode().IsRegular() {
		return nil, "", fmt.Errorf("a regular image file is required")
	}
	n, _ := io.ReadFull(f, peek)
	detected := format.Detect(filepath.Base(abs), "", peek[:n])
	if detected.Kind != format.KindImage {
		return nil, "", fmt.Errorf("not an image")
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, "", err
	}
	raw, err := io.ReadAll(io.LimitReader(f, s.Caps.Transport.MaxImage.Int64()+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(raw)) > s.Caps.Transport.MaxImage.Int64() {
		return nil, "", fmt.Errorf("image exceeds maximum image byte cap")
	}
	if err := visual.RejectUnsafeUserImage(detected.MIME, raw); err != nil {
		return nil, "", err
	}
	return raw, detected.MIME, nil
}

// readReferenceLines prefers the open document containing the selection.
func (s *References) readReferenceLines(ctx context.Context, p *project.Project, rootID, path string, startLine, endLine int) (string, error) {
	abs, root, err := projectroot.ResolveAbs(p.SourceRoots(), rootID, path)
	if err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(root.Path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(rootAbs, abs)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if s.sourceEditor != nil && s.sourceEditor.EditorDocuments != nil {
		document, open, draftErr := s.sourceEditor.EditorDocuments.OpenProjectText(ctx, p, root.ID, rel)
		if draftErr != nil {
			return "", draftErr
		}
		if open {
			return promptattach.SliceLines(document.Draft, startLine, endLine)
		}
	}
	read, err := projectsource.ReadProjectSource(p, projectsource.SourceReadRequest{Path: rel, RootID: root.ID})
	if err != nil {
		return "", err
	}
	if read.Binary || read.OverLimit || read.Encoding == "" {
		return "", fmt.Errorf("%s is not text the prompt can carry", rel)
	}
	return promptattach.SliceLines(read.Content, startLine, endLine)
}

// resolveReferencePath jails a reference and names the root it landed in, so
// the stored part carries identity a client can resolve without guessing.
func resolveReferencePath(p *project.Project, rootID, path, workspaceRootID string) (string, wire.NavigationTarget, error) {
	all := p.SourceRoots()
	if len(all) == 0 {
		return "", wire.NavigationTarget{}, fmt.Errorf("project has no attached folders")
	}
	abs, root, err := projectroot.ResolveAbs(all, rootID, path)
	if err != nil {
		return "", wire.NavigationTarget{}, err
	}
	target := wire.NavigationTarget{ProjectID: p.ID, RootID: root.ID, Path: projectroot.ScopeRel(root, abs)}
	target.WorktreeID, _ = p.BranchForRoot(root.ID).WorktreeID()
	admitted := project.RootRefsFrom(p)
	if _, ok := projectroot.RootRefByID(admitted, root.ID); !ok {
		// Use the absolute path when the attachment is outside standing tool scope.
		return abs, target, nil
	}
	rel := projectroot.Qualify(admitted, workspaceRootID, root, abs)
	if strings.TrimSpace(rel) == "" {
		return "", wire.NavigationTarget{}, projectroot.ErrPathEscape
	}
	return rel, target, nil
}

// lookupReferenceArtifact validates reused artifacts before they become provider image blocks.
func (s *References) lookupReferenceArtifact(ctx context.Context, sessionID, artifactID string) (string, error) {
	root, err := sessiontree.RootOf(ctx, s.SessionQueries, sessionID)
	if err != nil {
		return "", err
	}
	id, res := visual.ResolveRef(ctx, s.VisualStore, root, artifactID)
	if !res.IsPresent() {
		return "", fmt.Errorf("artifact %s: %s", artifactID, res.Note())
	}
	if _, err := providerwire.ValidateWireImage(res.Bytes(), res.Meta().Mime, s.Caps.Transport.MaxImage); err != nil {
		return "", err
	}
	return id, nil
}

func (s *References) lookupReferenceEvidence(ctx context.Context, projectID, sourceRef, hitKind, sessionID string) (promptattach.ReferenceEvidence, error) {
	if s.Database == nil {
		return promptattach.ReferenceEvidence{}, search.ErrEvidenceNotFound
	}
	row, err := search.LookupBySourceRef(ctx, s.Database, projectID, sourceRef, hitKind, sessionID)
	if err != nil {
		return promptattach.ReferenceEvidence{}, err
	}
	sourceContext, err := sourceref.ReadContext(ctx, s.Database, row.SessionID, row.MessageID)
	if err != nil {
		return promptattach.ReferenceEvidence{}, err
	}
	return promptattach.ReferenceEvidence{Snippet: row.Snippet, HitKind: row.HitKind, SessionID: row.SessionID, SourceContext: sourceContext}, nil
}
