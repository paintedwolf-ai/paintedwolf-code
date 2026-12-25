package sessionadmin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Transcript) HandleExportSessionTranscript(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "md"
	}
	if format != "md" && format != "json" {
		s.responses.Fail(w, wire.ApiErrorCodeExportFormatInvalid, "format must be md or json")
		return
	}

	sess, err := s.SessionStore.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}

	file, err := scratch.OpenAnonymous("", "transcript-export-*")
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}
	defer func() { _ = file.Close() }()
	if err := s.writeTranscriptExport(r.Context(), file, sess, format); err != nil {
		if errors.Is(err, store.ErrSessionNotFound) {
			s.responses.Fail(w, wire.ApiErrorCodeSessionNotFound, "chat not found")
			return
		}
		s.responses.InternalError(w, r, err)
		return
	}
	size, err := file.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		s.responses.InternalError(w, r, err)
		return
	}

	contentType := "text/markdown; charset=utf-8"
	if format == "json" {
		contentType = "application/json"
	}
	filename := sanitizeTranscriptExportFilename(sess.Title, sess.ID, format)
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, file)
}

// writeTranscriptExport writes the finished document to a file before any of it
// is sent: a failed read is then an error response, not a short download, and a
// slow download does not hold the transcript's read transaction open.
func (s *Transcript) writeTranscriptExport(ctx context.Context, file io.Writer, sess *wire.Session, format string) error {
	out := bufio.NewWriter(file)
	read := s.Sessions.Runner.Transcript.ReadWholeTranscript
	var err error
	if format == "json" {
		document := transcriptJSON{out: out}
		if err = read(ctx, sess.ID, document.add); err == nil {
			err = document.finish()
		}
	} else {
		var b strings.Builder
		writeMarkdownPreamble(&b, transcriptMarkdownOpts{Title: sess.Title, SessionID: sess.ID, ExportedAt: time.Now().UTC()})
		err = read(ctx, sess.ID, func(page wire.SessionTranscriptPage) error {
			if err := writeMarkdownMessages(&b, page.Messages); err != nil {
				return err
			}
			_, writeErr := out.WriteString(b.String())
			b.Reset()
			return writeErr
		})
	}
	if err != nil {
		return err
	}
	return out.Flush()
}

// transcriptJSON writes batches of one transcript as a single
// SessionTranscriptPage. Rows are written as they arrive; the facts about the
// whole page follow them.
type transcriptJSON struct {
	out     *bufio.Writer
	page    wire.SessionTranscriptPage
	started bool
	rows    int
}

const transcriptJSONRows = `{"messages":[`

func (d *transcriptJSON) add(batch wire.SessionTranscriptPage) error {
	if !d.started {
		d.started = true
		if _, err := d.out.WriteString(transcriptJSONRows); err != nil {
			return err
		}
		d.page = batch
		d.page.Messages = nil
	} else {
		maps.Copy(d.page.TurnClocks, batch.TurnClocks)
		maps.Copy(d.page.TurnLoads, batch.TurnLoads)
	}
	for _, msg := range batch.Messages {
		raw, err := json.Marshal(msg)
		if err != nil {
			return err
		}
		if d.rows > 0 {
			if err := d.out.WriteByte(','); err != nil {
				return err
			}
		}
		if _, err := d.out.Write(raw); err != nil {
			return err
		}
		d.rows++
	}
	return nil
}

func (d *transcriptJSON) finish() error {
	raw, err := json.Marshal(d.page)
	if err != nil {
		return err
	}
	rest, ok := bytes.CutPrefix(raw, []byte(transcriptJSONRows))
	if !ok {
		return errors.New("transcript page does not start with its messages")
	}
	_, err = d.out.Write(rest)
	return err
}
