package managedwrite

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/native/textutil/sedscript"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
	"github.com/lycaon/lycaon/internal/toolsecrets"
)

// PinRecorder retains source and destination revisions captured by Execute.
type PinRecorder interface {
	AppendRevisionPin(ctx context.Context, executionID string, pin toolcontract.ExecutionRevision) error
}

// PosixRegexEngine compiles public sed regex patterns (never secret bytes).
type PosixRegexEngine interface {
	Compile(ctx context.Context, pattern string, extended bool) (textsearch.PosixRegex, error)
	CompileFolded(ctx context.Context, pattern string, extended bool) (textsearch.PosixRegex, error)
}

// ExecuteDeps supplies the host services for the single managed file-write path.
type ExecuteDeps struct {
	Revisions    native.ExecutionRevisions
	Pins         PinRecorder
	Write        *native.WriteTool
	Paths        *projectpaths.ProgramPaths
	Memory       *toolcontract.ProgramMemory
	MaxFileBytes int64
	ExecutionID  string
	Regex        PosixRegexEngine
	Resolver     Resolver
}

// Result reports whether the managed file write published new bytes.
type Result struct {
	Published bool
}

type prevalidatedTarget struct {
	doc           *nativejq.Document
	compiledRegex textsearch.PosixRegex
	publicLines   []lineRecord
	matchedLine   int
	// selected are the line numbers the script's address names.
	selected map[int]bool
}

// searched is how much of the file the script's address let it search.
func (t prevalidatedTarget) searched() sourceview.Extent {
	lines := 0
	for _, selected := range t.selected {
		if selected {
			lines++
		}
	}
	return sourceview.Extent{Part: lines < len(t.publicLines)}
}

func prevalidateTarget(ctx context.Context, deps ExecuteDeps, req *Request, displayPath, content string) (prevalidatedTarget, error) {
	var state prevalidatedTarget
	var err error
	switch req.Kind {
	case KindScalarAssign:
		if req.ScalarAssign == nil {
			return state, errors.New("managed scalar assignment details missing")
		}
		state.doc, err = nativejq.OpenDocument(displayPath, req.ScalarAssign.ExplicitFormat, content)
		if err != nil {
			return state, err
		}
		if state.doc.DocumentCount() != 1 {
			return state, safecmd.Reject(policycode.JqEditResultCount, map[string]any{
				"path": displayPath, "count": state.doc.DocumentCount(),
			})
		}
		matched, err := state.doc.ValidateScalarTarget(req.ScalarAssign.Path, req.ScalarAssign.OldRefID != "")
		if err != nil {
			return state, err
		}
		if !matched {
			return state, safecmd.Reject(policycode.JqEditEmpty, map[string]any{
				"path": displayPath, "query": req.ScalarAssign.Query,
			})
		}
	case KindGuardedLineReplace:
		if req.GuardedLine == nil {
			return state, errors.New("managed line replacement details missing")
		}
		state.publicLines = splitLinesPreserveEOF(content)
		if state.selected, err = sedscript.SelectLines(ctx, deps.Memory, req.GuardedLine.Address, len(state.publicLines)); err != nil {
			return state, tools.CommandResourceRejection(err)
		}
		if req.GuardedLine.GuardedOldID == "" {
			state.compiledRegex, err = compilePublicSedRegex(ctx, deps.Regex, req.GuardedLine)
			if err != nil {
				return state, err
			}
			state.matchedLine, err = findUniquePublicRegexLine(ctx, state, displayPath, req.GuardedLine)
			if err != nil {
				return state, err
			}
		}
	default:
		return state, errors.New("unknown managed file write kind")
	}
	return state, nil
}

func selectResolver(deps ExecuteDeps, tc tools.ToolContext, req *Request) Resolver {
	if deps.Resolver != nil {
		return deps.Resolver
	}
	if tc.Effects.ResolveFileSecretWrite == nil {
		return nil
	}
	return ResolverFunc(func(ctx context.Context, tc tools.ToolContext, rr ResolveRequest) (*secretcap.Resolution, error) {
		ids := make([]string, 0, len(rr.Operands))
		for _, op := range rr.Operands {
			ids = append(ids, op.ID)
		}
		legacyDenied, ok := req.LegacyDeniedTools()
		if !ok {
			return nil, outsideSinkReject(req.Command, "command", "managed_write")
		}
		return tc.Effects.ResolveFileSecretWrite(ctx, tc, tools.FileSecretWriteRequest{
			Command:           rr.Command,
			TargetDisplayPath: rr.TargetDisplayPath,
			TargetAbsPath:     rr.TargetAbsPath,
			ReferenceIDs:      ids,
			LineOriented:      rr.LineOriented,
			LegacyDeniedTools: legacyDenied,
		})
	})
}

// Execute runs the single auditable host publication path for both native sed
// and native yq managed-secret file writes. Resolution occurs only after target
// binding, revision capture, and format/sink validation succeed.
func Execute(ctx context.Context, deps ExecuteDeps, tc tools.ToolContext, req *Request) (Result, error) {
	if req == nil {
		return Result{}, errors.New("managed file write request is required")
	}
	if _, ok := req.LegacyDeniedTools(); !ok {
		return Result{}, outsideSinkReject(req.Command, "command", "managed_write")
	}
	if deps.Write == nil || deps.Paths == nil || deps.Pins == nil {
		return Result{}, toolrejection.RejectInvalidArguments(policycode.CommandPlatformUnavailable, map[string]any{
			"command": req.Command, "capability": "the host managed file-write publication path",
		})
	}
	bound, err := deps.Paths.Bind(ctx, req.Target, true)
	if err != nil {
		return Result{}, err
	}
	if bound.Null {
		return Result{}, outsideSinkReject(req.Command, "path", "path")
	}
	displayPath := bound.Resolved.DisplayPath
	if displayPath == "" {
		displayPath = req.Target
	}

	source, err := deps.Revisions.CaptureSource(ctx, tc, bound.Resolved.Abs)
	if err != nil {
		return Result{}, err
	}
	if err := deps.Pins.AppendRevisionPin(ctx, deps.ExecutionID, source.Revision); err != nil {
		return Result{}, err
	}
	destination, err := deps.Revisions.CaptureDestination(ctx, tc, bound.Resolved.Abs)
	if err != nil {
		return Result{}, err
	}
	if err := deps.Pins.AppendRevisionPin(ctx, deps.ExecutionID, destination); err != nil {
		return Result{}, err
	}

	// Perform all non-secret structural, format, and match-count checks before
	// resolving any managed secret so lossy/invalid targets cause zero lookups.
	validated, err := prevalidateTarget(ctx, deps, req, displayPath, source.Content)
	if err != nil {
		return Result{}, explainUnmatched(ctx, tc, bound.Resolved.Abs, displayPath, source.Content, validated.searched(), err)
	}

	resolver := selectResolver(deps, tc, req)
	if resolver == nil {
		return Result{}, &toolrejection.ToolReject{Code: policycode.SecretReferenceUnavailable}
	}
	resolution, err := resolver.ResolveForFileWrite(ctx, tc, ResolveRequest{
		Command:           req.Command,
		TargetDisplayPath: displayPath,
		TargetAbsPath:     bound.Resolved.Abs,
		Operands:          req.Operands(),
		LineOriented:      req.LineOriented(),
	})
	if err != nil {
		return Result{}, err
	}
	defer resolution.Finish(ctx)

	var newText string
	switch req.Kind {
	case KindScalarAssign:
		newText, err = applyScalarAssign(validated.doc, source.Content, displayPath, req.ScalarAssign, resolution)
	case KindGuardedLineReplace:
		newText, err = applyGuardedLineReplace(ctx, validated, displayPath, req.GuardedLine, resolution)
	}
	if err != nil {
		err = toolsecrets.ReferenceEchoesInError(resolution, explainUnmatched(ctx, tc, bound.Resolved.Abs, displayPath, source.Content, validated.searched(), err))
		resolution.Withhold(ctx)
		return Result{}, err
	}
	if deps.MaxFileBytes > 0 && int64(len(newText)) > deps.MaxFileBytes {
		limitErr := toolsecrets.ReferenceEchoesInError(resolution, tools.CommandLimitExceeded("whole_file_bytes", deps.MaxFileBytes, int64(len(newText))))
		resolution.Withhold(ctx)
		return Result{}, limitErr
	}
	if newText == source.Content {
		resolution.Withhold(ctx)
		return Result{Published: false}, nil
	}

	writeTC := tc
	writeTC.Effects.Secrets = resolution
	writeTC.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceFile
	writeCtx := secretcap.WithResolution(ctx, resolution)

	writeRes, err := deps.Write.Apply(writeCtx, native.WriteInput{
		Path:        bound.Resolved.Abs,
		Content:     newText,
		Admission:   native.WriteExecutionPinned,
		Destination: destination,
		Sources:     []toolcontract.ExecutionRevision{source.Revision},
		Memory:      deps.Memory,
	}, writeTC)
	published := writeRes.Accepted || writeRes.Saved
	if err != nil {
		err = toolsecrets.ReferenceEchoesInError(resolution, err)
		resolution.Withhold(ctx)
		return Result{Published: published}, err
	}
	return Result{Published: published}, nil
}

// explainUnmatched adds to a refused search what is known of the file since the
// session last read it.
func explainUnmatched(ctx context.Context, tc tools.ToolContext, abs, displayPath, content string, extent sourceview.Extent, err error) error {
	reject, amended := toolrejection.Amend(err)
	if reject == nil || reject.Code != policycode.EditOldStringNotFound {
		return err
	}
	maps.Copy(reject.Data, sourceview.UnmatchedFacts(sourceview.SearchedText(ctx, tc, abs, displayPath, []byte(content), extent)))
	return amended
}

func resolveOperandValue(resolution *secretcap.Resolution, id string) (string, error) {
	return resolution.Substitute(secretmatch.ReferenceToken(id))
}

// applyScalarAssign sets the value in the one spelling every later screen of
// the file knows, and tells the resolution how the file spelled the old one.
func applyScalarAssign(doc *nativejq.Document, content, displayPath string, assign *ScalarAssignment, resolution *secretcap.Resolution) (string, error) {
	newVal, err := resolveOperandValue(resolution, assign.NewRefID)
	if err != nil {
		return "", err
	}
	var oldPtr *string
	if assign.OldRefID != "" {
		oldVal, err := resolveOperandValue(resolution, assign.OldRefID)
		if err != nil {
			return "", err
		}
		oldPtr = &oldVal
	}
	updated, matched, err := doc.AssignScalar(assign.Path, newVal, oldPtr, resolution.QuoteForFile)
	if err != nil {
		return "", err
	}
	if !matched {
		return "", safecmd.Reject(policycode.JqEditEmpty, map[string]any{
			"path": displayPath, "query": assign.Query,
		})
	}
	if oldPtr != nil {
		named, _, err := doc.AssignScalar(assign.Path, secretmatch.ReferenceToken(assign.OldRefID), nil, nil)
		if err != nil {
			return "", err
		}
		resolution.NoteSpelling(assign.OldRefID, replacedText(content, named))
	}
	return updated, nil
}

// replacedText is the part of before that differs in after.
func replacedText(before, after string) string {
	from, end := 0, len(before)
	for from < end && from < len(after) && before[from] == after[from] {
		from++
	}
	for tail := len(after); end > from && tail > from && before[end-1] == after[tail-1]; tail-- {
		end--
	}
	return before[from:end]
}

type lineRecord struct {
	text       string
	terminated bool
}

func splitLinesPreserveEOF(content string) []lineRecord {
	if content == "" {
		return nil
	}
	var lines []lineRecord
	for len(content) > 0 {
		idx := strings.IndexByte(content, '\n')
		if idx < 0 {
			lines = append(lines, lineRecord{text: content, terminated: false})
			break
		}
		lines = append(lines, lineRecord{text: content[:idx], terminated: true})
		content = content[idx+1:]
	}
	return lines
}

func joinLinesPreserveEOF(lines []lineRecord) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.text)
		if l.terminated {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func compilePublicSedRegex(ctx context.Context, engine PosixRegexEngine, spec *GuardedLineReplace) (textsearch.PosixRegex, error) {
	if engine == nil {
		return nil, toolrejection.RejectInvalidArguments(policycode.CommandPlatformUnavailable, map[string]any{
			"command": "sed", "capability": "the shared POSIX regex engine",
		})
	}
	if spec.Fold {
		return engine.CompileFolded(ctx, spec.Pattern, spec.Extended)
	}
	return engine.Compile(ctx, spec.Pattern, spec.Extended)
}

func findUniquePublicRegexLine(ctx context.Context, target prevalidatedTarget, displayPath string, spec *GuardedLineReplace) (int, error) {
	matchedIdx := -1
	matches := 0
	ordinal := max(spec.Ordinal, 1)
	for i, line := range target.publicLines {
		if !target.selected[i+1] {
			continue
		}
		found, err := lineHasOrdinalMatch(ctx, target.compiledRegex, []byte(line.text), ordinal)
		if err != nil {
			return -1, err
		}
		if found {
			matches++
			matchedIdx = i
		}
	}
	if err := checkUniqueLineMatch(displayPath, matches, len(target.publicLines)); err != nil {
		return -1, err
	}
	return matchedIdx, nil
}

func lineHasOrdinalMatch(ctx context.Context, regex textsearch.PosixRegex, subject []byte, ordinal int) (bool, error) {
	from, count, prevEnd := 0, 0, -1
	for from <= len(subject) {
		m, err := regex.Find(ctx, subject, from)
		if err != nil {
			return false, err
		}
		if m == nil {
			return false, nil
		}
		start, end := m[0], m[1]
		empty := start == end
		if empty && start == prevEnd {
			from = start + 1
			continue
		}
		count++
		if count >= ordinal {
			return true, nil
		}
		prevEnd = end
		from = end
		if empty {
			from = end + 1
		}
	}
	return false, nil
}

func checkUniqueLineMatch(displayPath string, matches, totalLines int) error {
	if matches == 0 {
		return &toolrejection.ToolReject{
			Code: policycode.EditOldStringNotFound,
			Data: map[string]any{
				"path":        displayPath,
				"total_lines": totalLines,
			},
		}
	}
	if matches > 1 {
		return &toolrejection.ToolReject{
			Code: policycode.EditOldStringAmbiguous,
			Data: map[string]any{
				"path":               displayPath,
				"occurrences":        matches,
				"selector_ambiguous": true,
			},
		}
	}
	return nil
}

func applyGuardedLineReplace(
	ctx context.Context,
	target prevalidatedTarget,
	displayPath string,
	spec *GuardedLineReplace,
	resolution *secretcap.Resolution,
) (string, error) {
	out := slices.Clone(target.publicLines)
	matchedIdx := target.matchedLine

	if spec.GuardedOldID != "" {
		oldBytes, err := resolveOperandValue(resolution, spec.GuardedOldID)
		if err != nil {
			return "", err
		}
		targetLine := spec.PublicPrefix + oldBytes + spec.PublicSuffix
		matches := 0
		matchedIdx = -1
		for i, line := range out {
			if !target.selected[i+1] {
				continue
			}
			if line.text == targetLine {
				matches++
				matchedIdx = i
			}
		}
		if err := checkUniqueLineMatch(displayPath, matches, len(out)); err != nil {
			return "", err
		}
		rendered, err := renderReplacement(spec.Replacement, nil, nil, resolution)
		if err != nil {
			return "", err
		}
		out[matchedIdx].text = string(rendered)
		return joinLinesPreserveEOF(out), nil
	}

	subject := []byte(out[matchedIdx].text)
	substituted, err := substitutePublicRegexLine(ctx, target.compiledRegex, subject, spec, resolution)
	if err != nil {
		return "", err
	}
	out[matchedIdx].text = string(substituted)
	return joinLinesPreserveEOF(out), nil
}

func substitutePublicRegexLine(
	ctx context.Context,
	regex textsearch.PosixRegex,
	subject []byte,
	spec *GuardedLineReplace,
	resolution *secretcap.Resolution,
) ([]byte, error) {
	ordinal := max(spec.Ordinal, 1)
	var out bytes.Buffer
	copied, from, count, prevEnd := 0, 0, 0, -1
	for from <= len(subject) {
		m, err := regex.Find(ctx, subject, from)
		if err != nil {
			return nil, err
		}
		if m == nil {
			break
		}
		start, end := m[0], m[1]
		empty := start == end
		if empty && start == prevEnd {
			from = start + 1
			continue
		}
		count++
		if count >= ordinal && (spec.Global || count == ordinal) {
			out.Write(subject[copied:start])
			rendered, err := renderReplacement(spec.Replacement, subject, m, resolution)
			if err != nil {
				return nil, err
			}
			out.Write(rendered)
			copied = end
			if !spec.Global {
				break
			}
		}
		prevEnd = end
		from = end
		if empty {
			from = end + 1
		}
	}
	out.Write(subject[copied:])
	return out.Bytes(), nil
}

func renderReplacement(pieces []ReplacementPiece, subject []byte, match []int, resolution *secretcap.Resolution) ([]byte, error) {
	var b bytes.Buffer
	for _, p := range pieces {
		switch p.Kind {
		case PieceLiteral:
			b.Write(p.Literal)
		case PieceSecretRef:
			val, err := resolveOperandValue(resolution, p.SecretID)
			if err != nil {
				return nil, err
			}
			b.WriteString(val)
		case PieceGroup:
			if match != nil && 2*p.Group+1 < len(match) {
				start, end := match[2*p.Group], match[2*p.Group+1]
				if start >= 0 && end >= start {
					b.Write(subject[start:end])
				}
			}
		}
	}
	return b.Bytes(), nil
}
