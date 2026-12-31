package literal

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"

	"github.com/lycaon/lycaon/internal/fileoutline"
	reposurvey "github.com/lycaon/lycaon/internal/survey"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// DomainOwners are the retained structured domain operations the outline,
// summarize and repo-map built-ins share. Their stdout is the explicit
// structured result, never a substitute for literal cat or grep output.
type DomainOwners struct {
	Summarize *survey.SummarizeTool
	Repo      *reposurvey.RepoTool
}

// repoMapBundle is the catalog map repo-map runs when --bundle is absent.
const repoMapBundle = "layout_overview"

// domainPath binds --path through the invocation cwd and returns the
// absolute address the domain owner resolves under its own authority.
func (inv *invocation) domainPath(required bool) (string, bool, error) {
	value, ok := inv.value("--path")
	if !ok {
		if required {
			return "", false, inv.usage(inv.name(), "--path PATH")
		}
		value = "."
	}
	if len(inv.operands()) > 0 {
		return "", false, inv.usage(inv.operands()[0], "no operands")
	}
	return inv.bindDomainPath(value)
}

func (inv *invocation) bindDomainPath(value string) (string, bool, error) {
	bound, err := inv.paths.Bind(inv.ctx, value, false)
	if err != nil {
		if reason, ok := projectpaths.UtilityFailure(inv.tc.Effects.Out, value, err); ok {
			inv.fail(1, value, reason)
			return "", false, nil
		}
		return "", false, err
	}
	return bound.Resolved.Abs, true, nil
}

func (inv *invocation) structured(value any) error {
	raw, err := literaljson.Marshal(value)
	if err != nil {
		return fmt.Errorf("%s encode: %w", inv.name(), err)
	}
	return inv.out.text(string(raw) + "\n")
}

// runOutline outlines the pinned captured text of one file.
func runOutline(inv *invocation) error {
	if _, ok, err := inv.domainPath(true); err != nil || !ok {
		return err
	}
	operand, _ := inv.value("--path")
	in, err := inv.open(operand, true)
	if err != nil || in == nil {
		return err
	}
	text, _, err := textfile.Decode(in.data, textfile.LimitsForRaw(max(int64(len(in.data)), 1)))
	if err == nil {
		label := in.bound.Resolved.DisplayPath
		outline, buildErr := fileoutline.BuildContent(inv.ctx, label, []byte(text), int64(len(text)))
		if buildErr != nil {
			return buildErr
		}
		resp, respErr := survey.OutlineResponse(label, outline)
		if respErr != nil {
			return respErr
		}
		return inv.structured(resp)
	}
	inv.fail(1, operand, "not a text file")
	return nil
}

func runSummarize(inv *invocation) error {
	if inv.owners.Domain.Summarize == nil {
		return platformUnavailable("summarize", "summarization owner")
	}
	if len(inv.operands()) > 0 {
		return inv.usage(inv.operands()[0], "no operands")
	}
	var paths []string
	for _, option := range inv.argv.Options("--path") {
		for _, value := range option.Values {
			abs, ok, err := inv.bindDomainPath(value.Value)
			if err != nil || !ok {
				return err
			}
			paths = append(paths, abs)
		}
	}
	content, hasContent := inv.value("--content")
	if len(paths) == 0 && !hasContent {
		return inv.usage(inv.name(), "--path PATH or --content TEXT")
	}
	focus, _ := inv.value("--focus")
	cursor, _ := inv.value("--cursor")
	pattern, _ := inv.value("--pattern")
	request := survey.SummarizeRequest{Content: content, Task: focus, Cursor: cursor, Pattern: pattern, Observe: inv.pinOpened}
	if len(paths) == 1 {
		request.Path = paths[0]
	} else {
		request.Paths = paths
	}
	resp, windows, err := inv.owners.Domain.Summarize.Summarize(inv.ctx, request, inv.tc)
	if err != nil {
		return err
	}
	resp.NextActions = slices.Clone(resp.NextActions)
	for i, action := range resp.NextActions {
		resp.NextActions[i], err = action.CommandFollowup()
		if err != nil {
			return fmt.Errorf("summarize follow-up: %w", err)
		}
	}
	for _, window := range windows {
		if !window.Inline {
			docID, docRev := captureWindowDocumentIdentity(inv.ctx, inv.tc, window.RootID, window.ScopeRel, window.Path, window.StartLine, window.EndLine, window.Body)
			tools.RecordProgramWindow(inv.ctx, tools.ProgramWindow{
				Path:             window.Path,
				RootID:           window.RootID,
				ScopeRel:         window.ScopeRel,
				DocumentID:       docID,
				DocumentRevision: docRev,
				StartLine:        window.StartLine,
				EndLine:          window.EndLine,
				Body:             window.Body,
			})
		}
	}
	return inv.structured(resp)
}

// captureWindowDocumentIdentity pins the shared document ID and revision at
// summarize time when the window matches the exact whole open document.
func captureWindowDocumentIdentity(ctx context.Context, tc tools.ToolContext, rootID, scopeRel, displayPath string, startLine, endLine int, body string) (string, int64) {
	if startLine != 1 || body == "" || rootID == "" || scopeRel == "" || scopeRel == "." {
		return "", 0
	}
	var resolved projectpaths.Resolved
	found := false
	for _, root := range tc.Source.Roots {
		if root.ID == rootID {
			resolved = projectpaths.Resolved{
				Root:        root,
				ScopeRel:    scopeRel,
				Abs:         filepath.Join(root.Path, filepath.FromSlash(scopeRel)),
				DisplayPath: displayPath,
			}
			found = true
			break
		}
	}
	if !found {
		return "", 0
	}
	documents, address, ok := sourceview.DocumentsFor(tc, resolved)
	if !ok {
		return "", 0
	}
	branch, err := tc.SourceBranch(address.RootID)
	if err != nil {
		return "", 0
	}
	doc, open, err := documents.OpenDocument(ctx, tc.Identity.ProjectID, branch, address.RootID, address.Path)
	if err != nil || !open || doc.ID == "" || doc.Revision <= 0 {
		return "", 0
	}
	lines := toolkit.SplitLines(doc.Text)
	if !tools.MatchesWholeDocumentWindow(doc, lines, startLine, endLine, body) {
		return "", 0
	}
	return doc.ID, doc.Revision
}

func validateRepoMapPath(ctx context.Context, paths *projectpaths.ProgramPaths, argv commandprogram.BoundArgv, span toolcontract.SourceSpan) error {
	path := "."
	if option, ok := argv.Last("--path"); ok && len(option.Values) != 0 {
		path = option.Values[0].Value
	}
	bound, err := paths.Bind(ctx, path, false)
	if _, ok := projectpaths.UtilityFailure(nil, path, err); ok {
		return nil
	}
	if err != nil {
		return projectpaths.WithPathRejection(err, span)
	}
	if sandbox.HasParentTraversal(bound.Resolved.Abs) {
		return toolrejection.RejectInvalidArguments(policycode.SurveyPathEscape, map[string]any{"path": bound.Resolved.Abs})
	}
	return nil
}

// runRepoMap runs one catalog bundle. Its probes read catalog and directory
// metadata only; it opens no file content to pin.
func runRepoMap(inv *invocation) error {
	var depth *int64
	if _, ok := inv.value("--depth"); ok {
		value, err := inv.integer("--depth", 0, false)
		if err != nil {
			return err
		}
		depth = &value
	}
	if inv.owners.Domain.Repo == nil {
		return platformUnavailable("repo-map", "survey owner")
	}
	abs, ok, err := inv.domainPath(false)
	if err != nil || !ok {
		return err
	}
	bundle, hasBundle := inv.value("--bundle")
	if !hasBundle {
		bundle = repoMapBundle
	}
	resp, err := inv.owners.Domain.Repo.Survey(inv.ctx, reposurvey.RepoRequest{Bundle: bundle, Path: abs, LayoutDepth: depth}, inv.tc)
	if err != nil {
		return err
	}
	return inv.structured(resp)
}
