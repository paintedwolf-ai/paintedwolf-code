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
	now, kept, known, err := w.keptFormat(ctx, *selected, present)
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

// keptFormat is the present format and the one that the changes which stay leave
// the file in. They are not known if a version does not name its own.
func (w semanticRewinder) keptFormat(ctx context.Context, selected sourceledger.RewindFile, present sourceledger.RestorableVersion) (now, kept fileFormat, known bool, err error) {
	history := formatHistory{at: map[string][2]fileFormat{}}
	known = true
	reach := func(version sourceledger.RestorableVersion, undone bool, restores string) {
		format, named := versionFormat(version)
		if known = known && named; known {
			history.reach(version.ID, format, undone, restores)
		}
	}
	err = w.s.history.VisitRewindHistory(ctx, selected, func(step sourceledger.RewindStep) error {
		// Taking an undo back wrote the undone text anew, out of its inverse's reach.
		if step.RollsBack {
			return errNoExactUndo
		}
		// A state that no change produced was not made by an undone one either.
		reach(step.Before, false, "")
		reach(step.After, step.Undone, step.Restores)
		return nil
	})
	if errors.Is(err, sourceledger.ErrVersionUnavailable) || errors.Is(err, sourceledger.ErrHistoryNotFound) {
		err = errNoExactUndo
	}
	if err != nil {
		return fileFormat{}, fileFormat{}, false, err
	}
	reach(present, false, "")
	return history.now, history.kept, known, nil
}

// reach passes to the next version. A change that stays decides what it
// changed; one that brought a version back also brings back who had decided there.
func (h *formatHistory) reach(version string, format fileFormat, undone bool, restores string) {
	switch {
	case len(h.at) == 0:
		h.kept = format
	case !undone:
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
