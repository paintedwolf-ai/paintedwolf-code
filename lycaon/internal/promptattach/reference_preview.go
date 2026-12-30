package promptattach

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/runeclamp"
)

// Reference previews bound both bytes scanned and bytes retained; a path stays readable in place.
func externalReferencePreview(r io.Reader, name, mime, hint string, size int64, start, end int, budget *TurnPreviewBudget) string {
	allowance := budget.claimText(size + int64(len(hint)+1))
	if start > 0 {
		return selectedReferencePreview(r, name, mime, hint, start, end, allowance)
	}
	contentLimit := allowance - len(hint) - 1
	if contentLimit <= 0 {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(contentLimit+utf8.UTFMax)))
	if err != nil {
		return ""
	}
	preview, _, clipped := truncatePrefix(string(raw), contentLimit)
	if !utf8.ValidString(preview) || strings.ContainsRune(preview, 0) {
		return ""
	}
	truncated := clipped || size > int64(len(raw))
	body := hint + "\n" + preview
	if truncated {
		body += "\n" + TruncationMarker(int64(len(preview)), size)
	}
	return FormatFence(name, mime, body, truncated, fmt.Sprintf("bytes=%q", fmt.Sprint(size)))
}

func selectedReferencePreview(r io.Reader, name, mime, hint string, start, end, allowance int) string {
	limit := allowance - len(hint) - 1
	if limit <= 0 {
		return ""
	}
	br := bufio.NewReaderSize(io.LimitReader(r, Active().Materialization.MaxBody.Int64()), min(limit+1, 4096))
	var text strings.Builder
	keptLines := 0
	more := false
	for line := 1; line <= end; line++ {
		if line < start {
			if !skipBoundedLine(br, limit+1) {
				return ""
			}
			continue
		}
		rawLine, eof, exceeded, err := readBoundedLine(br, limit+1)
		if err != nil {
			return ""
		}
		if len(rawLine) == 0 && eof && !exceeded {
			break
		}
		sep := 0
		if keptLines > 0 {
			sep = 1
		}
		remaining := limit - text.Len() - sep
		if remaining <= 0 {
			more = true
			break
		}
		if keptLines > 0 {
			text.WriteByte('\n')
		}
		keptLines++
		if exceeded || len(rawLine) > remaining {
			text.WriteString(runeclamp.CutBytes(string(rawLine), remaining))
			more = true
			break
		}
		text.Write(rawLine)
		if text.Len() >= limit {
			if line < end && !eof {
				if _, peekErr := br.Peek(1); peekErr == nil {
					more = true
				}
			}
			break
		}
		if eof {
			break
		}
	}
	preview := text.String()
	if keptLines == 0 || !utf8.ValidString(preview) || strings.ContainsRune(preview, 0) {
		return ""
	}
	body := hint + "\n" + preview
	if more {
		body += "\n" + runeclamp.Marker + "[truncated: more follows]"
	}
	return FormatFence(name, mime, body, more)
}

func skipBoundedLine(br *bufio.Reader, maxBytes int) bool {
	seen := 0
	for {
		frag, err := br.ReadSlice('\n')
		seen += len(frag)
		if err == nil {
			return true
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if seen >= maxBytes {
				return false
			}
			continue
		}
		return errors.Is(err, io.EOF) && seen > 0
	}
}

func readBoundedLine(br *bufio.Reader, maxBytes int) (line []byte, eof bool, exceeded bool, err error) {
	var buf []byte
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				take := maxBytes - len(buf)
				if take > 0 {
					buf = append(buf, frag[:take]...)
				}
				return bytes.TrimSuffix(bytes.TrimSuffix(buf, []byte("\n")), []byte("\r")), false, true, nil
			}
			buf = append(buf, frag...)
		}
		if rerr == nil {
			return bytes.TrimSuffix(bytes.TrimSuffix(buf, []byte("\n")), []byte("\r")), false, false, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			return bytes.TrimSuffix(bytes.TrimSuffix(buf, []byte("\n")), []byte("\r")), true, false, nil
		}
		return nil, false, false, rerr
	}
}
