package sourceledger

import (
	"errors"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"math"
	"strings"

	"github.com/lycaon/lycaon/internal/textfile"
)

func attributionText(text string) string { return strings.ReplaceAll(text, "\r\n", "\n") }

func decodeTextSnapshot(raw []byte) (string, bool) {
	text, err := openTextSnapshot(raw)
	return text, err == nil
}

func openTextSnapshot(raw []byte) (string, error) {
	doc, _, err := textfile.Open(raw, textfile.LimitsForRaw(sourceblob.MaxRevisionContentBytes))
	return doc.Text(), err
}

func attributedTextLength(text string) (uint32, error) {
	var length uint32
	for _, r := range text {
		units := uint32(1)
		if r > 0xffff {
			units = 2
		}
		if length > math.MaxUint32-units {
			return 0, errors.New("source text exceeds attribution capacity")
		}
		length += units
	}
	return length, nil
}
