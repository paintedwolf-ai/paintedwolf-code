package worker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// Causes that only the comparison of the versions' text and entries finds.
const (
	CauseBaseTooLarge      checkpoint.ConflictCause = "base_too_large"
	CauseSideUnreadable    checkpoint.ConflictCause = "side_unreadable"
	CauseSideTooLarge      checkpoint.ConflictCause = "side_too_large"
	CauseSideNotText       checkpoint.ConflictCause = "side_not_text"
	CauseSideEncoding      checkpoint.ConflictCause = "side_encoding"
	CauseNotRegular        checkpoint.ConflictCause = "not_regular"
	CauseProjectFolderOnly checkpoint.ConflictCause = "project_folder_only"
	CauseFolderPermissions checkpoint.ConflictCause = "folder_permissions"
)

type conflictSide string

const (
	sideBase    conflictSide = "base"
	sideProject conflictSide = "project"
	sideWorker  conflictSide = "worker"
)

// conflictWhy is one cause of a conflict with the facts that its sentence names.
type conflictWhy struct {
	Cause    checkpoint.ConflictCause
	Side     conflictSide
	Other    string
	Encoding string
}

func (why conflictWhy) text(ctx context.Context) (string, error) {
	text, err := guidance.RenderGuidance(ctx, "enrich/overlay-conflict-cause", map[string]any{
		"cause": string(why.Cause), "side": string(why.Side), "other": why.Other, "encoding": why.Encoding,
		"limit_mib": promoteConflictMaxFileBytes >> 20,
	})
	if err != nil {
		return "", fmt.Errorf("render conflict cause %s: %w", why.Cause, err)
	}
	if text = strings.TrimSpace(text); text == "" {
		return "", fmt.Errorf("conflict cause %q has no text", why.Cause)
	}
	return text, nil
}

func (c PromoteConflict) whyText(ctx context.Context) ([]string, error) {
	out := make([]string, 0, len(c.why))
	for _, why := range c.why {
		text, err := why.text(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, nil
}

// sideVersion is one version of a file as far as it was read.
type sideVersion struct {
	body         []byte
	exists, read bool
	// dropped means that it is too large to hold.
	dropped bool
}

func versionOf(content checkpoint.Content) sideVersion {
	return sideVersion{body: content.Body, exists: true, read: !content.Large, dropped: content.Large}
}

// show gives a conflict the text of its versions. When one has no text to show, it names that one
// and shows none, so that no version looks like an empty file.
func (c *PromoteConflict) show(base, project, worker sideVersion) {
	var unread, tooLarge, opaque, encoded []conflictWhy
	text := func(side conflictSide, version sideVersion) string {
		switch {
		case !version.exists:
		case version.dropped || len(version.body) > promoteConflictMaxFileBytes:
			tooLarge = append(tooLarge, conflictWhy{Cause: CauseSideTooLarge, Side: side})
		case !version.read:
			unread = append(unread, conflictWhy{Cause: CauseSideUnreadable, Side: side})
		default:
			value, detection, err := textfile.Decode(version.body, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
			if err != nil {
				opaque = append(opaque, conflictWhy{Cause: CauseSideNotText, Side: side})
				return ""
			}
			if len(version.body) > 0 {
				encoded = append(encoded, conflictWhy{Cause: CauseSideEncoding, Side: side, Encoding: detection.Encoding})
			}
			return value
		}
		return ""
	}
	c.Primary, c.Branch, c.Base = text(sideProject, project), text(sideWorker, worker), text(sideBase, base)
	shared := c.Reason == api.WorkerPromoteReasonSharedTarget
	if slices.ContainsFunc(encoded, func(why conflictWhy) bool { return why.Encoding != encoded[0].Encoding }) {
		if !shared {
			c.Reason = api.WorkerPromoteReasonEncodingChanged
		}
		c.why = append(c.why, encoded...)
	}
	hidden := slices.Concat(unread, tooLarge, opaque)
	c.why = append(c.why, hidden...)
	switch {
	case shared:
	case len(unread) > 0:
		c.Reason = api.WorkerPromoteReasonUnreadable
	case len(opaque) > 0:
		c.Reason = api.WorkerPromoteReasonArtifact
	}
	if len(hidden) > 0 {
		c.Base, c.Primary, c.Branch = "", "", ""
	}
}
