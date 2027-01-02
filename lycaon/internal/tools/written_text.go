package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/pkg/api"
)

// WroteText checks the syntax of a text that is in place, for the call's
// result. It never stops the write.
func (c ToolContext) WroteText(ctx context.Context, abs string, before syntaxhealth.Before, after string) {
	c.wroteTextAt(ctx, c.WrittenPath(abs), before, after)
}

// LandedText is WroteText for a file that the caller already names as the model
// does.
func (c ToolContext) LandedText(ctx context.Context, path string, before syntaxhealth.Before, after string) {
	c.wroteTextAt(ctx, path, before, after)
}

func (c ToolContext) wroteTextAt(ctx context.Context, path string, before syntaxhealth.Before, after string) {
	if c.Effects.Out == nil || path == "" {
		return
	}
	checked := syntaxhealth.Check(ctx, path, before, after)
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) {
		o.written.Merge(checked)
		if c.Effects.Secrets.HasBoundValues() {
			o.writtenSecrets = append(o.writtenSecrets, c.Effects.Secrets)
		}
	})
}

// MovedText records that a file took another path. text is what it holds, and
// replaced is the text that was there.
func (c ToolContext) MovedText(ctx context.Context, from, to string, text, replaced syntaxhealth.Before) {
	if c.Effects.Out == nil {
		return
	}
	moved := syntaxhealth.CheckMove(ctx, c.WrittenPath(from), c.WrittenPath(to), text, replaced)
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) { o.written.Merge(moved) })
}

// MovedFolder records that a folder took another path.
func (c ToolContext) MovedFolder(from, to string) {
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) { o.written.Moved(c.WrittenPath(from), c.WrittenPath(to)) })
}

// RemovedPath records that a file or folder is gone.
func (c ToolContext) RemovedPath(abs string) {
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) { o.written.Gone(c.WrittenPath(abs)) })
}

// WrittenPath names a host path as the model addresses it.
func (c ToolContext) WrittenPath(abs string) string {
	if root, rel, ok := c.SourceLocation(abs); ok && rel != "" {
		return projectroot.DisplayPath(c.Source.Roots, c.Source.ActiveRootID, root.ID, rel)
	}
	canonical := func(dir string) string {
		if dir == "" {
			return ""
		}
		return fspath.CanonicalPath(dir)
	}
	areas := projectroot.SessionAreas{Scratch: canonical(c.Host.SessionScratchDir), Output: canonical(c.Host.SessionOutputDir)}
	if path, ok := areas.DisplayAbs(fspath.CanonicalPath(abs), "@"); ok {
		return path
	}
	return abs
}

// StateSyntaxFindings puts what the syntax check finds in the files the call
// left into the facts of its result. The texts are in place, so the end of the
// call does not end the comparison with the earlier ones.
func (c ToolContext) StateSyntaxFindings(ctx context.Context) {
	if c.Effects.Out == nil {
		return
	}
	var written syntaxhealth.Written
	// A part of the call may have written a value that the call itself lacks.
	var screen secretcap.EchoScreen
	screen.Add(c.Effects.Secrets)
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) {
		written = o.written.Take()
		for _, secrets := range o.writtenSecrets {
			screen.Add(secrets)
		}
	})
	findings := written.Findings(context.WithoutCancel(ctx), screen.ReferenceEchoes)
	if findings == nil {
		return
	}
	var subject *api.FeedbackSubject
	if found, _ := findings["syntax_found"].([]string); len(found) > 0 {
		subject = &api.FeedbackSubject{Kind: "path", ID: found[0]}
	}
	c.Effects.Out.WithLock(func(o *ToolInvocationOut) {
		o.Facts = o.Facts.WithFeedback(policycode.SyntaxCheckFindings, findings, subject)
	})
}
