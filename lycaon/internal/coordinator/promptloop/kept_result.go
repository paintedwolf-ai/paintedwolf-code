package promptloop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// keepResult keeps the whole result a tool handed over as a session file and
// names its path in the reply, which it shortens when it is long. It returns
// nil, and leaves the reply alone, when there is nothing to keep or the file
// could not be made.
func (l *toolBatch) keepResult(ctx context.Context, sess *api.Session, tc api.ToolCall, toolCtx tools.ToolContext, run *toolInvocation) *outputviews.View {
	kept := run.captures.keptResult
	dir := strings.TrimSpace(toolCtx.Host.SessionOutputDir)
	if kept == nil || !run.succeeded() || sess == nil || dir == "" || l.Tools.Deps.OutputViews == nil {
		return nil
	}
	text := l.Projection.projectToolResultForStorage(ctx, kept.Text, tc.Args).content
	// The reply may show only part of the text, so the policy for tool results
	// has to see all of it here.
	if _, blocked := l.Closeout.evaluateContentAnchor(ctx, sess, oar.AnchorContentToolResult, oar.ContentObservation{Segments: []oar.ContentSegment{
		oarContentSegment(text, api.MessageRoleTool, api.MessageOriginRetrieval, api.ContentAuthorityNone, api.ContentTrustTierUntrusted, tc.Name),
	}}, tc.Name, tc.Args); blocked {
		spillWireLog.Info("tool result not kept: withheld by policy", "tool", tc.Name, "session_id", sess.ID)
		return nil
	}
	view, err := l.publishKeptText(ctx, sess, tc, dir, text, kept.Sources)
	if err != nil {
		spillWireLog.Warn("tool result not kept", "tool", tc.Name, "session_id", sess.ID, "error", err)
		return nil
	}
	if shorter, cut := tooloutput.FitWireJSON(run.content, tools.KeptReplyBytes); cut {
		run.content, run.captures.sourceReads = shorter, nil
	}
	run.content = tooloutput.NameOutputs(run.content, view.OutputPath)
	return &view
}

func (l *toolBatch) publishKeptText(ctx context.Context, sess *api.Session, tc api.ToolCall, dir, text string, sources []string) (outputviews.View, error) {
	hostDataDir, err := project.EnsureHostDataDir(l.Tools.Deps.DataDir, sess.ProjectID)
	if err != nil {
		return outputviews.View{}, err
	}
	_, maxSpillBytes := l.toolResultLimits(ctx, sess)
	blob := tooloutput.SpillWholeRaw(ctx, hostDataDir, tooloutput.Screened(text), maxSpillBytes)
	if blob.SpillPath == "" {
		return outputviews.View{}, fmt.Errorf("retain %d bytes: %s", len(text), blob.RejectCode)
	}
	req := spilledView(blob, tc.Name, tc.ID, dir)
	req.OccurrenceKey, req.Origin = keptOccurrence(tc.Name, blob.RetainedSHA256, sources), "tool_result"
	return l.Tools.publishView(ctx, sess, req, sources)
}

// spilledView describes the session file for text already in the blob store.
func spilledView(blob tooloutput.WireSpillOutcome, tool, callID, dir string) outputviews.PublishRequest {
	return outputviews.PublishRequest{
		ToolName:       tool,
		ToolCallID:     callID,
		BlobRelPath:    blob.SpillPath,
		BlobSHA256:     blob.RetainedSHA256,
		Representation: outputviews.Representation(blob.Representation),
		Complete:       blob.Complete,
		RetainedBytes:  int64(blob.SpillBytes),
		OriginalBytes:  int64(blob.OriginalBytes),
		OutputDir:      dir,
	}
}

// keptOccurrence makes the same text from the same sources one file, however
// often a session asks for it.
func keptOccurrence(tool, digest string, sources []string) string {
	sum := sha256.Sum256([]byte(strings.Join(sources, "\x00")))
	return "kept:" + tool + ":" + digest + ":" + hex.EncodeToString(sum[:])
}

// publishView publishes a result file of the session. Its origin is recorded
// before the file exists, so nobody can read the file without it.
func (l *toolInvocations) publishView(ctx context.Context, sess *api.Session, req outputviews.PublishRequest, sources []string) (outputviews.View, error) {
	req.SessionID, req.ProjectID = sess.ID, sess.ProjectID
	if len(sources) > 0 {
		path, err := req.ResultPath()
		if err != nil {
			return outputviews.View{}, err
		}
		if l.Deps.RecordResultOrigin == nil {
			return outputviews.View{}, fmt.Errorf("no record for the origin of %s", path)
		}
		if err := l.Deps.RecordResultOrigin(ctx, sess, req.ToolName, path, sources); err != nil {
			return outputviews.View{}, fmt.Errorf("record the origin of %s: %w", path, err)
		}
	}
	return l.Deps.OutputViews.Publish(ctx, req)
}

func outputViewMetadata(view outputviews.View) tooloutput.OutputViewMetadata {
	return tooloutput.OutputViewMetadata{
		OutputPath:     view.OutputPath,
		Representation: string(view.Representation),
		Complete:       view.Complete,
		RetainedBytes:  view.RetainedBytes,
		OriginalBytes:  view.OriginalBytes,
	}
}
