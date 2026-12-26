package editordoc

import (
	"context"
	"errors"
	"slices"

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
	errFormatUnknown = &inexactUndo{"earlier_format_unknown"}
	errVersionUnread = &inexactUndo{"version_unavailable"}
	errUndoRewritten = &inexactUndo{"later_change"}
)

// undoneFormat follows a file through its changes as if the undone ones had
// never been made: the encoding of the file, and the ending of each line.
type undoneFormat struct {
	history *sourceledger.History
	file    sourceledger.RewindFile
	// unmarked is the document's encoding, which names what the bytes of a
	// version without a byte order mark do not.
	unmarked string
	steps    []sourceledger.RewindStep
	followedFormat
}

type followedFormat struct {
	version        string
	encoding, kept string
	endings        *textfile.EndingHistory
}

func (w semanticRewinder) newUndoneFormat(d *Document, file sourceledger.RewindFile) *undoneFormat {
	return &undoneFormat{history: w.s.history, file: file, unmarked: d.Encoding}
}

// follow passes the changes recorded since the last call. It starts again if
// one of them took back a change that it passed.
func (f *undoneFormat) follow(ctx context.Context) error {
	steps, err := f.history.RewindSteps(ctx, f.file)
	switch {
	case errors.Is(err, sourceledger.ErrUndoRewritten):
		return errUndoRewritten
	case errors.Is(err, sourceledger.ErrHistoryNotFound):
		return errFormatUnknown
	case err != nil:
		return err
	}
	passed := len(f.steps)
	if passed > len(steps) || !slices.Equal(f.steps, steps[:passed]) {
		passed, f.followedFormat = 0, followedFormat{}
	}
	f.steps = steps
	for _, step := range steps[passed:] {
		// A state that no recorded change produced was not made by an undone one.
		if err := f.reach(ctx, step.Before, false); err != nil {
			return err
		}
		if err := f.reach(ctx, step.After, step.Undone); err != nil {
			return err
		}
	}
	return nil
}

func (f *undoneFormat) reach(ctx context.Context, version string, undone bool) error {
	if f.endings != nil && version == f.version {
		return nil
	}
	text, encoding, err := f.read(ctx, version)
	if err != nil {
		return err
	}
	if f.endings == nil {
		f.kept, f.endings = encoding, textfile.NewEndingHistory(text)
	} else {
		if encoding != f.encoding && !undone {
			f.kept = encoding
		}
		f.endings.Change(text, undone)
	}
	f.version, f.encoding = version, encoding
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
