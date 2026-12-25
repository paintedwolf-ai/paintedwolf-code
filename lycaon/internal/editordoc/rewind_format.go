package editordoc

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
)

// errNoExactUndo reports a file that cannot be told exactly without the undone turns.
var errNoExactUndo = errors.New("undone file is not known exactly")

// undoneFileText is text as a file without the undone turns, in the encoding
// and line endings that the changes which stay chose.
func (w semanticRewinder) undoneFileText(ctx context.Context, d *Document, text string, selected *sourceledger.RewindFile, present sourceledger.RestorableVersion) (fileText, error) {
	file, err := w.s.documentFileText(ctx, d, text, present.Content)
	if err != nil {
		return fileText{}, err
	}
	now, known := versionFormat(present)
	if known {
		var kept fileFormat
		kept, known, err = w.keptFormat(ctx, *selected, present)
		if err != nil {
			return fileText{}, err
		}
		if known {
			file.encoding = kept.encoding
			// Text of a single line has no line ending to go back to.
			if kept.lines != now.lines && kept.lines.eol != "" {
				file.content, file.eol, file.guessed = textfile.WithLineEndingsOf(kept.text, text)
			}
		}
	}
	if file.guessed {
		return fileText{}, errNoExactUndo
	}
	return file, nil
}

type fileFormat struct {
	encoding string
	lines    lineFormat
	// text is a file with these line endings, which tells mixed ones line by line.
	text string
}

// lineFormat is empty for a text of a single line.
type lineFormat struct {
	eol   string
	mixed bool
}

// versionFormat reads the format of a retained version. UTF-16 without a byte
// order mark does not name itself, so its format is not known.
func versionFormat(version sourceledger.RestorableVersion) (fileFormat, bool) {
	text, detection, err := textfile.Decode(version.Content, textfile.LimitsForRaw(projectsource.SourceWriteMaxBytes))
	if err != nil {
		return fileFormat{}, false
	}
	format := fileFormat{encoding: detection.Encoding, text: text}
	if strings.Contains(text, "\n") {
		_, format.lines.eol, format.lines.mixed = normalizeEOL(text)
	}
	return format, true
}

// formatHistory follows a file's format through its changes as if the undone
// ones had never been made.
type formatHistory struct {
	now, kept fileFormat
	// at holds, for every version passed, its format and the one kept there.
	at map[string][2]fileFormat
}

// keptFormat is the format that the changes which stay leave the file in. It is
// not known if one of the versions does not name its own.
func (w semanticRewinder) keptFormat(ctx context.Context, selected sourceledger.RewindFile, present sourceledger.RestorableVersion) (fileFormat, bool, error) {
	errUnknown := errors.New("format not known")
	var history *formatHistory
	reach := func(version sourceledger.RestorableVersion, undone bool, restores string) error {
		format, known := versionFormat(version)
		if !known {
			return errUnknown
		}
		if history == nil {
			history = &formatHistory{now: format, kept: format, at: map[string][2]fileFormat{}}
		}
		history.reach(version.ID, format, undone, restores)
		return nil
	}
	err := w.s.history.VisitRewindHistory(ctx, selected, func(step sourceledger.RewindStep) error {
		// A state that no change produced was not made by an undone one either.
		if err := reach(step.Before, false, ""); err != nil {
			return err
		}
		return reach(step.After, step.Undone, step.Restores)
	})
	if err == nil {
		err = reach(present, false, "")
	}
	switch {
	case errors.Is(err, errUnknown):
		return fileFormat{}, false, nil
	case errors.Is(err, sourceledger.ErrVersionUnavailable), errors.Is(err, sourceledger.ErrHistoryNotFound):
		return fileFormat{}, false, errNoExactUndo
	case err != nil:
		return fileFormat{}, false, err
	}
	return history.kept, true, nil
}

// reach passes to the next version. A change that stays decides what it
// changed; one that brought a version back also brings back who had decided there.
func (h *formatHistory) reach(version string, format fileFormat, undone bool, restores string) {
	if !undone {
		restored, passed := h.at[restores]
		if format.encoding != h.now.encoding {
			h.kept.encoding = format.encoding
			if passed && restored[0].encoding == format.encoding {
				h.kept.encoding = restored[1].encoding
			}
		}
		if format.lines != h.now.lines {
			h.kept.lines, h.kept.text = format.lines, format.text
			if passed && restored[0].lines == format.lines {
				h.kept.lines, h.kept.text = restored[1].lines, restored[1].text
			}
		}
	}
	h.now = format
	h.at[version] = [2]fileFormat{format, h.kept}
}
