package projectsource

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/textfile"
)

const sourceMutationDigestBufBytes = 32 * 1024

// testObserveMutationDigestRead is nil in production; unit tests may attach it
// to record bytes consumed by bounded verification reads.
var testObserveMutationDigestRead func(plan *sourceMutationPlan, consumed int64)

type boundedCountingReader struct {
	r        io.Reader
	limit    int64
	consumed int64
	exceeded bool
}

func newBoundedCountingReader(r io.Reader, limit int64) *boundedCountingReader {
	if limit < 0 {
		limit = 0
	}
	return &boundedCountingReader{r: r, limit: limit}
}

func (b *boundedCountingReader) Read(p []byte) (int, error) {
	remaining := b.limit + 1 - b.consumed
	if remaining <= 0 {
		b.exceeded = true
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.r.Read(p)
	b.consumed += int64(n)
	if b.consumed > b.limit {
		b.exceeded = true
	}
	return n, err
}

func streamBoundedSHA256Check(r io.Reader, limit int64, checkCancel func() error) (string, int64, bool, error) {
	if checkCancel != nil {
		if err := checkCancel(); err != nil {
			return "", 0, false, err
		}
	}
	reader := newBoundedCountingReader(r, limit)
	hasher := sha256.New()
	var buf [sourceMutationDigestBufBytes]byte
	for {
		if checkCancel != nil {
			if err := checkCancel(); err != nil {
				return "", reader.consumed, false, err
			}
		}
		n, err := reader.Read(buf[:])
		if n > 0 {
			if reader.exceeded {
				return "", reader.consumed, true, nil
			}
			_, _ = hasher.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			if reader.exceeded {
				return "", reader.consumed, true, nil
			}
			return hex.EncodeToString(hasher.Sum(nil)), reader.consumed, false, nil
		}
		if err != nil {
			return "", reader.consumed, false, err
		}
	}
}

func streamBoundedSHA256(ctx context.Context, r io.Reader, limit int64) (string, int64, bool, error) {
	var checkCancel func() error
	if ctx != nil {
		checkCancel = ctx.Err
	}
	return streamBoundedSHA256Check(r, limit, checkCancel)
}

func planExpectedAfterSize(plan *sourceMutationPlan) (expected int64, known bool, limit int64) {
	if plan == nil {
		return 0, false, SourceWriteMaxBytes
	}
	if plan.AfterSize > 0 {
		return plan.AfterSize, true, plan.AfterSize
	}
	if plan.After != nil {
		size := int64(len(plan.After))
		return size, true, size
	}
	if plan.AfterSHA == textfile.SHA256(nil) {
		return 0, true, 0
	}
	return 0, false, SourceWriteMaxBytes
}

func openPlanTargetFile(plan *sourceMutationPlan) (*os.File, error) {
	if plan == nil {
		return nil, ErrSourceMutationDiverged
	}
	if plan.OutsideParentIdentity != "" {
		return OpenBoundOutsideSourceFile(plan.Path, plan.OutsideParentIdentity)
	}
	if plan.RootPath != "" && plan.Path != "" {
		return fseffect.OpenRead(fseffect.Location{
			Root: plan.RootPath,
			Rel:  filepath.FromSlash(plan.Path),
		})
	}
	return nil, ErrSourceMutationDiverged
}

func planMatchesAfterDigest(ctx context.Context, plan *sourceMutationPlan) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	f, err := openPlanTargetFile(plan)
	if err != nil {
		return false, nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	expected, known, limit := planExpectedAfterSize(plan)
	if known && info.Size() != expected {
		if testObserveMutationDigestRead != nil {
			testObserveMutationDigestRead(plan, 0)
		}
		return false, nil
	}
	got, consumed, exceeded, err := streamBoundedSHA256(ctx, f, limit)
	if testObserveMutationDigestRead != nil {
		testObserveMutationDigestRead(plan, consumed)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	if exceeded {
		return false, nil
	}
	return got == plan.AfterSHA, nil
}
