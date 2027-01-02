package toolhost

import (
	"context"
	"errors"
	"io/fs"
	"syscall"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// databaseOpenText routes code-table file reads (lines, definitions.body,
// files.content) through ExecutionRevisions — the same file reader used by cat.
func databaseOpenText(revisions native.ExecutionRevisions, tc tools.ToolContext) func(ctx context.Context, absPath, relPath string, explicit bool) (relation.TextFile, bool, bool, error) {
	return func(ctx context.Context, absPath, relPath string, explicit bool) (relation.TextFile, bool, bool, error) {
		if !explicit {
			if err := projectpaths.AdmitRuledRead(tc, absPath); err != nil {
				var ruled *projectpaths.PathRuleError
				if errors.As(err, &ruled) {
					projectpaths.RecordLeftOut(tc.Effects.Out, ruled)
					return relation.TextFile{}, false, true, nil
				}
				return relation.TextFile{}, false, false, err
			}
		}
		var (
			stream native.ExecutionStream
			err    error
		)
		if explicit {
			stream, err = revisions.OpenNamedStream(ctx, tc, absPath, 0)
		} else {
			stream, err = revisions.OpenStream(ctx, tc, absPath, 0)
		}
		if err != nil {
			err = projectpaths.PathOperationError(relPath, err)
			if reject := toolrejection.AsToolReject(err); reject != nil {
				switch reject.Code {
				case policycode.ReadPathNotFound, policycode.ReadIsDirectory:
					return relation.TextFile{}, false, false, nil
				}
				return relation.TextFile{}, false, false, reject
			}
			var ruled *projectpaths.PathRuleError
			if errors.As(err, &ruled) {
				projectpaths.RecordLeftOut(tc.Effects.Out, ruled)
				return relation.TextFile{}, false, true, nil
			}
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EISDIR) {
				return relation.TextFile{}, false, false, nil
			}
			if !explicit && errors.Is(err, fs.ErrPermission) {
				return relation.TextFile{}, false, true, nil
			}
			return relation.TextFile{}, false, false, err
		}
		if stream.FirstNullOffset >= 0 {
			_ = stream.Reader.Close()
			return relation.TextFile{}, false, false, nil
		}
		pin, _ := stream.Revision.SourcePin()
		version := stream.Revision.ContentSHA256
		if version == "" {
			version = pin.SHA256
		}
		return relation.TextFile{
			Path:        relPath,
			FileVersion: version,
			Pin: relation.SourcePin{
				SourceID:       pin.SourceID,
				Revision:       pin.Revision,
				SHA256:         pin.SHA256,
				Representation: string(pin.Representation),
				StartByte:      pin.StartByte,
				EndByte:        pin.EndByte,
			},
			Reader: stream.Reader,
		}, true, false, nil
	}
}
