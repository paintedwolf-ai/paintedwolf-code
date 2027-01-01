package mutation

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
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

// publishSecretText publishes a staged text that names secrets. held is false
// when the text names none.
func (s *fileStage) publishSecretText(ctx context.Context, reader io.Reader) (published commandprogram.OutputPublished, held bool, err error) {
	staged, err := io.ReadAll(reader)
	if err != nil {
		return published, false, errors.Join(err, s.admission.Abandon(ctx, err))
	}
	text := string(staged)
	named := secretmatch.ReferenceIDs(text)
	if len(named) == 0 {
		return published, false, nil
	}
	for _, id := range named {
		if !slices.Contains(s.secretIDs, id) {
			// Formatting joined a reference that no word held.
			err := &toolrejection.ToolReject{Code: policycode.SecretReferenceOutsideSink, Data: map[string]any{"field": s.operator, "secret_place": "found_text"}}
			return published, true, errors.Join(err, s.admission.Abandon(ctx, err))
		}
	}
	appends := s.target.append && s.target.pin.Mode != toolcontract.AbsentRevision
	place := secretcap.WholeText
	if appends {
		open, err := s.owners.Revisions.EndsInsideLine(ctx, s.tools, s.target.abs, s.target.pin)
		if err != nil {
			return published, true, errors.Join(err, s.admission.Abandon(ctx, err))
		}
		if open {
			place = secretcap.TextAfterOpenLine
		}
	}
	published, err = s.admission.PublishText(ctx, tools.CommandOutputText{Text: text, Place: place}, func(ctx context.Context, tc tools.ToolContext, resolved string) (commandprogram.OutputPublished, error) {
		result, err := s.owners.applyWrite(ctx, tc, native.WriteInput{Path: s.target.abs, Exact: true, Replaces: !appends && !s.edits, Bytes: []byte(resolved), Append: appends, Memory: s.owners.Revisions.Memory, Admission: native.WriteExecutionPinned, Destination: s.target.pin, Mode: secretFileMode}, nil)
		saved := commandprogram.OutputPublished{PublishedRevision: result.PublishedSHA256}
		if result.AcceptedRevision > 0 {
			saved.AcceptedRevision = strconv.FormatInt(result.AcceptedRevision, 10)
		}
		saved.Appended = appends && (err == nil || saved != commandprogram.OutputPublished{})
		return saved, err
	})
	return published, true, err
}
