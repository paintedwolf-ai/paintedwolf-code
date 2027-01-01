package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// Causes that only the comparison of the versions' text and entries finds.
const (
	CauseBothChanged        checkpoint.ConflictCause = "both_changed"
	CauseSideUnreadable     checkpoint.ConflictCause = "side_unreadable"
	CauseSideTooLarge       checkpoint.ConflictCause = "side_too_large"
	CauseSideNotText        checkpoint.ConflictCause = "side_not_text"
	CauseSideEncoding       checkpoint.ConflictCause = "side_encoding"
	CauseMergedTooLarge     checkpoint.ConflictCause = "merged_too_large"
	CauseMergedNotEncodable checkpoint.ConflictCause = "merged_not_encodable"
	CauseNotRegular         checkpoint.ConflictCause = "not_regular"
	CauseProjectFolderOnly  checkpoint.ConflictCause = "project_folder_only"
	CauseFolderPermissions  checkpoint.ConflictCause = "folder_permissions"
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

// notMergeable is a conflict of versions whose text cannot be compared; it names each of them.
func notMergeable(rel string, cause checkpoint.ConflictCause, versions map[conflictSide][]byte) PromoteConflict {
	why := []conflictWhy{{Cause: cause}}
	for _, side := range []conflictSide{sideProject, sideWorker} {
		body, present := versions[side]
		if !present {
			continue
		}
		if len(body) > promoteConflictMaxFileBytes {
			why = append(why, conflictWhy{Cause: CauseSideTooLarge, Side: side})
		} else if _, ok := openPromoteText(body); !ok {
			why = append(why, conflictWhy{Cause: CauseSideNotText, Side: side})
		}
	}
	return artifactConflict(rel, why...)
}
