package mutation

import (
	"context"
	"errors"
	"io"
	"os"
	"strconv"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// secretFileMode keeps a new file that holds a secret to the person it is for.
const secretFileMode os.FileMode = 0o600

// publishSecretText publishes a staged text that holds marks with the values
// in their places.
func (s *fileStage) publishSecretText(ctx context.Context) (published commandprogram.OutputPublished, err error) {
	refuse := func(err error) (commandprogram.OutputPublished, error) {
		return published, errors.Join(err, s.admission.Abandon(ctx, err))
	}
	reader, err := s.spool.Reader()
	if err != nil {
		return refuse(err)
	}
	staged, err := io.ReadAll(reader)
	if err != nil {
		return refuse(err)
	}
	if s.admission.PublishText == nil {
		return refuse(&toolrejection.ToolReject{Code: policycode.SecretValueOpaque, Data: map[string]any{"opaque_operation": s.operator}})
	}
	if secretmatch.ContainsReferenceToken(string(staged)) {
		// The program read this reference; only what it states becomes a value.
		return refuse(&toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink, Data: map[string]any{"field": s.operator, "secret_place": "found_text"}})
	}
	text := s.marks.Public(string(staged))
	appends := s.target.append && s.target.pin.Mode != toolcontract.AbsentRevision
	place := secretcap.WholeText
	if appends {
		open, err := s.owners.Revisions.EndsInsideLine(ctx, s.tools, s.target.abs, s.target.pin)
		if err != nil {
			return refuse(err)
		}
		if open {
			place = secretcap.TextAfterOpenLine
		}
	}
	return s.admission.PublishText(ctx, tools.CommandOutputText{Text: text, Place: place}, func(ctx context.Context, tc tools.ToolContext, resolved string) (commandprogram.OutputPublished, error) {
		result, err := s.owners.applyWrite(ctx, tc, native.WriteInput{Path: s.target.abs, Exact: true, Replaces: !appends && !s.edits, Bytes: []byte(resolved), Append: appends, Memory: s.owners.Revisions.Memory, Admission: native.WriteExecutionPinned, Destination: s.target.pin, Mode: secretFileMode}, nil)
		saved := commandprogram.OutputPublished{PublishedRevision: result.PublishedSHA256}
		if result.AcceptedRevision > 0 {
			saved.AcceptedRevision = strconv.FormatInt(result.AcceptedRevision, 10)
		}
		saved.Appended = appends && (err == nil || saved != commandprogram.OutputPublished{})
		return saved, err
	})
}
