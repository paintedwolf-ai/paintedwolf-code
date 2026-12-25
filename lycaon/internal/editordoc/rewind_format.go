package editordoc

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// inexactUndo reports a file that cannot be told exactly without the undone
// turns, with the code of the reason.
type inexactUndo struct{ code string }

func (e *inexactUndo) Error() string { return "undone file is not known exactly: " + e.code }

var (
	errFormatUnknown   = &inexactUndo{"earlier_format_unknown"}
	errVersionUnread   = &inexactUndo{"version_unavailable"}
	errRewrittenByUndo = &inexactUndo{"later_change"}
)

// undoneFormat follows a file through its changes as if the undone ones had
// never been made: the encoding of the file, and the ending of each line.
type undoneFormat struct {
	history *sourceledger.History
	file    sourceledger.RewindFile
	// unmarked is the document's encoding, which names what the bytes of a
	// version without a byte order mark do not.
	unmarked string

	ordinal int64
	version string
	// passed holds every version on the way, with its format where a later
	// undo went back to it.
	passed map[string]*versionFormat
	versionFormat
}

type versionFormat struct {
	encoding, kept string
	endings        *textfile.EndingHistory
}

func (w semanticRewinder) newUndoneFormat(d *Document, file sourceledger.RewindFile) *undoneFormat {
	return &undoneFormat{history: w.s.history, file: file, unmarked: d.Encoding, passed: map[string]*versionFormat{}}
}

// follow passes the changes recorded since the last call.
func (f *undoneFormat) follow(ctx context.Context) error {
	steps, err := f.history.RewindSteps(ctx, f.file, f.ordinal)
	if err != nil {
		return err
	}
	restored := make(map[string]bool)
	for _, step := range steps {
		if format, passed := f.passed[step.Restores]; passed && format == nil {
			*f = undoneFormat{history: f.history, file: f.file, unmarked: f.unmarked, passed: map[string]*versionFormat{}}
			return f.follow(ctx)
		}
		restored[step.Restores] = true
	}
	for _, step := range steps {
		// A state that no recorded change produced was not made by an undone one.
		if err := f.reach(ctx, step.Before, sourceledger.RewindStep{}, restored); err != nil {
			return err
		}
		if err := f.reach(ctx, step.After, step, restored); err != nil {
			return err
		}
		f.ordinal = step.Ordinal
	}
	return nil
}

func (f *undoneFormat) reach(ctx context.Context, id string, step sourceledger.RewindStep, restored map[string]bool) error {
	if id == f.version && f.endings != nil {
		return nil
	}
	text, encoding, err := f.read(ctx, id)
	if err != nil {
		return err
	}
	earlier := f.passed[step.Restores]
	switch {
	case f.endings == nil:
		f.kept, f.endings = encoding, textfile.NewEndingHistory(text)
	case earlier != nil:
		if encoding != f.encoding {
			f.kept = encoding
			if earlier.encoding == encoding {
				f.kept = earlier.kept
			}
		}
		// Taking an undo back writes the undone text anew, out of its inverse's reach.
		if f.endings.Restore(text, earlier.endings) && step.RollsBack {
			return errRewrittenByUndo
		}
	default:
		if encoding != f.encoding && !step.Undone {
			f.kept = encoding
		}
		f.endings.Change(text, step.Undone)
	}
	f.version, f.encoding = id, encoding
	f.passed[id] = nil
	if restored[id] {
		f.passed[id] = &versionFormat{encoding: f.encoding, kept: f.kept, endings: f.endings.Clone()}
	}
	return nil
}

func (f *undoneFormat) read(ctx context.Context, id string) (text, encoding string, err error) {
	version, err := f.history.ReadRestorableVersion(ctx, f.file.Expected.ProjectID, id)
	if errors.Is(err, sourceledger.ErrVersionUnavailable) || errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return "", "", errVersionUnread
	}
	if err != nil {
		return "", "", err
	}
	if version.State != api.SourceVersionStateContent {
		return "", "", errFormatUnknown
	}
	limits := textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes)
	text, detection, err := textfile.Decode(version.Content, limits)
	if err == nil {
		return text, detection.Encoding, nil
	}
	document, _, err := textfile.OpenAsUTF16WithoutBOM(version.Content, f.unmarked, limits)
	if err != nil {
		return "", "", errFormatUnknown
	}
	return document.Text(), document.Encoding(), nil
}

// bytes is the file with text, which is its text without the undone changes.
func (f *undoneFormat) bytes(text string) ([]byte, error) {
	content, known := f.endings.Apply(text)
	if !known {
		return nil, errFormatUnknown
	}
	return textfile.EncodeBounded(content, f.kept, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
}
