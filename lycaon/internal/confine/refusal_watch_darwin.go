//go:build darwin && cgo

package confine

/*
#include <os/log.h>
#include <stdlib.h>

static void confine_refusal_mark(const char *message) {
    os_log(OS_LOG_DEFAULT, "%{public}s", message);
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// refusalStreamFile identifies orphaned streams by PID and start time.
const refusalStreamFile = "refusal-watch.json"

// maxStreamDiagnostic bounds the stream's stderr kept for the unavailable reason.
const maxStreamDiagnostic = 512

type recordedStream struct {
	PID   int   `json:"pid"`
	Start int64 `json:"start"`
}

// logStreamSource reads kernel sandbox reports from the unified log.
type logStreamSource struct {
	stateRoot string
	custody   ProcessCustody
}

func newRefusalSource(stateRoot string, custody ProcessCustody) refusalSource {
	return logStreamSource{stateRoot: stateRoot, custody: custody}
}

func (s logStreamSource) open(ctx context.Context, selfPID int) (io.ReadCloser, func() error, error) {
	s.reclaim()
	predicate := fmt.Sprintf(
		`(senderImagePath ENDSWITH "/Sandbox" AND (eventMessage CONTAINS %q OR eventMessage ENDSWITH %q OR eventMessage CONTAINS %q)) OR (processID == %d AND eventMessage BEGINSWITH %q)`,
		refusalTagPrefix, truncatedReportSuffix, forbiddenSandboxReinitOp, selfPID, refusalMarkPrefix,
	)
	cmd := exec.CommandContext(ctx, "/usr/bin/log", "stream", "--style", "ndjson", "--predicate", predicate)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{buf: &stderr, max: maxStreamDiagnostic}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	err = cmd.Start()
	if err != nil {
		return nil, nil, err
	}
	s.record(cmd.Process.Pid)
	forget := func() {}
	if s.custody.Track != nil {
		forget = s.custody.Track(cmd.Process.Pid)
	}
	wait := func() error {
		err := cmd.Wait()
		forget()
		s.forget(cmd.Process.Pid)
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return errors.Join(err, errors.New(detail))
		}
		return err
	}
	return stdout, wait, nil
}

func (logStreamSource) mark(message string) {
	cMessage := C.CString(message)
	defer C.free(unsafe.Pointer(cMessage))
	C.confine_refusal_mark(cMessage)
}

// reclaim ends the streams of earlier engines. One that it cannot end stays on
// record for the next engine.
func (s logStreamSource) reclaim() {
	if s.custody.End == nil {
		return
	}
	s.changeRecord(func(streams []recordedStream) []recordedStream {
		return slices.DeleteFunc(streams, func(prior recordedStream) bool {
			return prior.PID == os.Getpid() || s.custody.End(osprocess.Incarnation{PID: prior.PID, Start: prior.Start}) == nil
		})
	})
}

func (s logStreamSource) record(pid int) {
	start, ok := osprocess.StartTime(pid)
	if !ok {
		return
	}
	s.changeRecord(func(streams []recordedStream) []recordedStream {
		return append(streams, recordedStream{PID: pid, Start: start})
	})
}

func (s logStreamSource) forget(pid int) {
	s.changeRecord(func(streams []recordedStream) []recordedStream {
		return slices.DeleteFunc(streams, func(recorded recordedStream) bool { return recorded.PID == pid })
	})
}

// changeRecord rewrites the recorded streams, one JSON value each.
func (s logStreamSource) changeRecord(change func([]recordedStream) []recordedStream) {
	path := s.path()
	if path == "" {
		return
	}
	var before []recordedStream
	if data, err := os.ReadFile(path); err == nil {
		for values := json.NewDecoder(bytes.NewReader(data)); ; {
			var stream recordedStream
			if values.Decode(&stream) != nil {
				break
			}
			if stream.PID > 0 {
				before = append(before, stream)
			}
		}
	}
	after := change(slices.Clone(before))
	switch {
	case len(after) == 0:
		_ = os.Remove(path)
	case !slices.Equal(before, after):
		var data bytes.Buffer
		values := json.NewEncoder(&data)
		for _, stream := range after {
			_ = values.Encode(stream) //nolint:errchkjson // two numbers
		}
		_, _ = fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.PathLocation(path), Source: &data, Mode: 0o600, DirMode: 0o700,
		})
	}
}

func (s logStreamSource) path() string {
	if strings.TrimSpace(s.stateRoot) == "" {
		return ""
	}
	return filepath.Join(s.stateRoot, refusalStreamFile)
}

// limitedWriter keeps the first max bytes written to it.
type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		w.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}
