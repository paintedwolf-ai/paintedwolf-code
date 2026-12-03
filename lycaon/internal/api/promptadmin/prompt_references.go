package promptadmin

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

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
	sessionID := ""
	projectID := ""
	workspaceRootID := ""
	if sess != nil {
		sessionID = sess.ID
		projectID = strings.TrimSpace(sess.ProjectID)
		workspaceRootID = sess.WorkspaceRootID
	}
	return promptattach.ReferenceDeps{
		SessionProjectID: projectID,
		WorkspaceRootID:  workspaceRootID,
		MaxImageBytes:    s.Caps.Transport.MaxImage.Int64(),
		ResolvePath: func(refProjectID, rootID, path string) (string, wire.NavigationTarget, error) {
			return s.resolveReferencePath(ctx, refProjectID, rootID, path, workspaceRootID)
		},
		LookupArtifact: func(artifactID string) (string, error) {
			return s.lookupReferenceArtifact(ctx, sessionID, artifactID)
		},
		LookupEvidence: func(refProjectID, sourceRef, hitKind, hitSessionID string) (promptattach.ReferenceEvidence, error) {
			return s.lookupReferenceEvidence(ctx, refProjectID, sourceRef, hitKind, hitSessionID)
		},
		ReadLines: func(refProjectID, rootID, path string, startLine, endLine int) (string, error) {
			return s.readReferenceLines(ctx, refProjectID, rootID, path, startLine, endLine)
		},
		ReadImage: func(refProjectID, rootID, path string) ([]byte, string, error) {
			return s.readReferenceImage(ctx, refProjectID, rootID, path)
		},
	}
}

func (s *References) readReferenceImage(ctx context.Context, projectID, rootID, path string) ([]byte, string, error) {
	p, err := s.Projects.Get(ctx, strings.TrimSpace(projectID))
	if err != nil || p == nil {
		return nil, "", fmt.Errorf("project not found")
	}
	abs, _, err := resolvePromptReferenceTarget(p.SourceRoots(), rootID, path)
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
func (s *References) readReferenceLines(ctx context.Context, projectID, rootID, path string, startLine, endLine int) (string, error) {
	p, err := s.Projects.Get(ctx, strings.TrimSpace(projectID))
	if err != nil || p == nil {
		return "", fmt.Errorf("project not found")
	}
	abs, root, err := resolvePromptReferenceTarget(p.SourceRoots(), rootID, path)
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
		document, open, draftErr := s.sourceEditor.EditorDocuments.OpenText(ctx, p.ID, p.SourceBranch, root.ID, rel)
		if draftErr == nil && open {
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
func (s *References) resolveReferencePath(ctx context.Context, projectID, rootID, path, workspaceRootID string) (string, wire.NavigationTarget, error) {
	p, err := s.Projects.Get(ctx, strings.TrimSpace(projectID))
	if err != nil || p == nil {
		return "", wire.NavigationTarget{}, fmt.Errorf("project not found")
	}
	all := p.SourceRoots()
	if len(all) == 0 {
		return "", wire.NavigationTarget{}, fmt.Errorf("project has no attached folders")
	}
	abs, root, err := resolvePromptReferenceTarget(all, rootID, path)
	if err != nil {
		return "", wire.NavigationTarget{}, err
	}
	target := wire.NavigationTarget{ProjectID: p.ID, RootID: root.ID, Path: projectroot.ScopeRel(root, abs)}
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

// resolvePromptReferenceTarget resolves a prompt reference path. When rootID is
// supplied, path is resolved strictly inside that root: literal root-relative
// paths are honored first (no cross-root @label switching), and legacy restored
// secondary-root paths carrying that same root's own @label/ prefix fall back
// to the stripped literal path when no literal @label entry exists on disk.
// When rootID is empty, legacy qualified @label/... resolution via
// projectroot.ResolveAbs is preserved.
func resolvePromptReferenceTarget(roots []projectroot.RootRef, rootID, rawPath string) (string, projectroot.RootRef, error) {
	if len(roots) == 0 {
		return "", projectroot.RootRef{}, projectroot.ErrNoProjectRoots
	}
	if strings.ContainsRune(rawPath, 0) {
		return "", projectroot.RootRef{}, fmt.Errorf("path contains NUL byte")
	}
	wantRoot := strings.TrimSpace(rootID)
	if wantRoot == "" {
		return projectroot.ResolveAbs(roots, "", rawPath)
	}
	root, ok := projectroot.RootRefByID(roots, wantRoot)
	if !ok {
		return "", projectroot.RootRef{}, fmt.Errorf("%w: %s", projectroot.ErrUnknownRootLabel, wantRoot)
	}
	full, resolvedRoot, err := resolveLiteralUnderRoot(root, rawPath)
	if err != nil {
		return "", projectroot.RootRef{}, err
	}
	if stripped, matched := stripOwnRootLabel(root.Label, rawPath); matched {
		if _, statErr := os.Stat(full); os.IsNotExist(statErr) {
			return resolveLiteralUnderRoot(root, stripped)
		}
	}
	return full, resolvedRoot, nil
}

func stripOwnRootLabel(label, rawPath string) (string, bool) {
	label = strings.TrimSpace(label)
	if label == "" {
		return "", false
	}
	slashed := strings.ReplaceAll(strings.TrimSpace(rawPath), "\\", "/")
	if !strings.HasPrefix(slashed, "@") {
		return "", false
	}
	rest := strings.TrimPrefix(slashed, "@")
	slash := strings.Index(rest, "/")
	if slash < 0 {
		if strings.EqualFold(rest, label) {
			return ".", true
		}
		return "", false
	}
	if !strings.EqualFold(rest[:slash], label) {
		return "", false
	}
	suffix := strings.TrimPrefix(rest[slash:], "/")
	if suffix == "" {
		return ".", true
	}
	return suffix, true
}

func resolveLiteralUnderRoot(root projectroot.RootRef, rawPath string) (string, projectroot.RootRef, error) {
	raw := strings.TrimSpace(rawPath)
	if raw == "" {
		return "", projectroot.RootRef{}, projectroot.ErrNoProjectRoots
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", projectroot.RootRef{}, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, rawPath)
	}
	slashed := strings.ReplaceAll(raw, "\\", "/")
	for _, seg := range strings.Split(slashed, "/") {
		if seg == ".." {
			return "", projectroot.RootRef{}, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, rawPath)
		}
	}
	rootAbs, err := filepath.Abs(root.Path)
	if err != nil {
		return "", projectroot.RootRef{}, fmt.Errorf("invalid root path: %w", err)
	}
	rootAbs = filepath.Clean(rootAbs)
	clean := filepath.Clean(filepath.FromSlash(slashed))
	if filepath.IsAbs(clean) {
		return "", projectroot.RootRef{}, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, rawPath)
	}
	full := filepath.Join(rootAbs, clean)
	relCheck, err := filepath.Rel(rootAbs, full)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(os.PathSeparator)) {
		return "", projectroot.RootRef{}, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, rawPath)
	}
	if rootReal, err := filepath.EvalSymlinks(rootAbs); err == nil {
		if targetReal, err := filepath.EvalSymlinks(full); err == nil {
			realRel, relErr := filepath.Rel(rootReal, targetReal)
			if relErr != nil || realRel == ".." || strings.HasPrefix(realRel, ".."+string(os.PathSeparator)) {
				return "", projectroot.RootRef{}, fmt.Errorf("%w: %q", projectroot.ErrPathEscape, rawPath)
			}
		}
	}
	return full, root, nil
}

// lookupReferenceArtifact validates reused artifacts before they become provider image blocks.
func (s *References) lookupReferenceArtifact(ctx context.Context, sessionID, artifactID string) (string, error) {
	root := sessiontree.RootID(ctx, s.SessionQueries, sessionID)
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
