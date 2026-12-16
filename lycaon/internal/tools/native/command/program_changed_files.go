package command

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// changedFiles is a program's completed file effects as its receipt states
// them. Every path comes from the screened list, which is retained and
// published as $output/<program>.effects like the program's other streams.
type changedFiles struct {
	// paths are the screened recorded paths in effect order, at most
	// tools.MaxChangedFiles of them.
	paths []string
	// total counts unique recorded paths, including those past paths.
	total int
	// listPath names the published full list.
	listPath string
	// incomplete marks a list the host could not record or screen whole:
	// total is a lower bound and no list is published.
	incomplete bool
}

func (c changedFiles) empty() bool { return c.total == 0 && !c.incomplete }

func (c changedFiles) omitted() int { return c.total - len(c.paths) }

// retainChangedFiles screens the recorded paths once and retains the whole
// list as the program's effects stream before publication commits.
func (r *ProgramRuntime) retainChangedFiles(ctx context.Context, run *programRun, outputs *invocation.ProgramOutputRetention, scope captureprojection.Scope) (changedFiles, error) {
	out := run.tc.Effects.Out
	if out == nil {
		return changedFiles{}, nil
	}
	defer func() { _ = out.CloseChangedFilesSpool() }()
	prefix, spilled, incomplete := snapshotChangedFiles(run.tc)
	if len(prefix) == 0 && spilled == 0 && !incomplete {
		return changedFiles{}, nil
	}
	withSpill := spilled > 0 && !incomplete
	spill, redacted, err := r.screenChangedFiles(ctx, run, scope, prefix, withSpill)
	if withSpill && (err != nil || !spill.Complete) {
		// The whole list could not be screened; the receipt states the recorded prefix.
		if spill != nil {
			_ = spill.Close()
		}
		incomplete = true
		spill, redacted, err = r.screenChangedFiles(ctx, run, scope, prefix, false)
	}
	if err != nil {
		return changedFiles{}, err
	}
	defer func() { _ = spill.Close() }()
	paths, total, err := readChangedFiles(ctx, spill, len(prefix))
	if err != nil {
		return changedFiles{}, err
	}
	files := changedFiles{paths: paths, total: total}
	if incomplete || !spill.Complete {
		files.incomplete = true
		files.total = max(total, len(prefix)+spilled)
		return files, nil
	}
	if strings.TrimSpace(run.tc.Host.SessionOutputDir) == "" {
		return files, nil
	}
	program := run.root.Identity.ProgramID
	retained := invocation.RetainedOutput{Stream: "effects", Reference: invocation.ChangedFilesReference(program), Complete: true, Redacted: redacted}
	if _, err := outputs.Attach(ctx, program, retained, spill); err != nil {
		return changedFiles{}, err
	}
	files.listPath = "$output/" + program + ".effects"
	return files, nil
}

// screenChangedFiles screens the recorded paths as JSON lines in effect order:
// the in-memory prefix, then, with spilled, the deduplicated overflow.
func (r *ProgramRuntime) screenChangedFiles(ctx context.Context, run *programRun, scope captureprojection.Scope, prefix []string, spilled bool) (*tooloutput.StreamSpill, bool, error) {
	list, writer := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := writeChangedFiles(ctx, run.tc, prefix, spilled, writer)
		_ = writer.CloseWithError(err)
		written <- err
	}()
	spill, redacted, err := r.retainScreenedOutput(ctx, run, list, "effects", programSpillLimit(run), scope)
	// A screen that stopped early leaves the writer blocked on the pipe.
	_ = list.CloseWithError(io.ErrClosedPipe)
	if writeErr := <-written; writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		err = errors.Join(err, writeErr)
	}
	if err != nil {
		if spill != nil {
			_ = spill.Close()
		}
		return nil, false, err
	}
	return spill, redacted, nil
}

func writeChangedFiles(ctx context.Context, tc tools.ToolContext, prefix []string, spilled bool, w io.Writer) error {
	line := func(display string) error {
		encoded, err := literaljson.Marshal(display)
		if err != nil {
			return err
		}
		_, err = w.Write(append(encoded, '\n'))
		return err
	}
	seen := make(map[string]struct{}, len(prefix))
	for _, display := range prefix {
		seen[display] = struct{}{}
		if err := line(display); err != nil {
			return err
		}
	}
	if !spilled {
		return nil
	}
	_, err := dedupSpilledChangedFiles(ctx, tc.Effects.Out.WalkSpilledChangedFiles, func(absPath string) string { return commandDirDisplay(tc, absPath) }, seen, line)
	return err
}

// readChangedFiles reads the screened list: its first inline paths and its
// line count. A line that screening rewrote past JSON is stated as screened.
func readChangedFiles(ctx context.Context, spill *tooloutput.StreamSpill, inline int) ([]string, int, error) {
	body, err := spill.Open(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = body.Close() }()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 16<<10), 1<<20)
	paths := make([]string, 0, inline)
	total := 0
	for scanner.Scan() {
		total++
		if len(paths) == inline {
			continue
		}
		var display string
		if json.Unmarshal(scanner.Bytes(), &display) != nil {
			display = strings.ToValidUTF8(scanner.Text(), "�")
		}
		paths = append(paths, display)
	}
	return paths, total, scanner.Err()
}

func hasChangedFiles(tc tools.ToolContext) bool {
	if tc.Effects.Out == nil {
		return false
	}
	var has bool
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		has = len(o.ChangedFiles.Paths) > 0 || o.ChangedFiles.Omitted > 0 || o.ChangedFiles.Incomplete
	})
	return has
}

func snapshotChangedFiles(tc tools.ToolContext) (effects []string, preOmitted int, incomplete bool) {
	if tc.Effects.Out == nil {
		return nil, 0, false
	}
	var raw []string
	tc.Effects.Out.WithLock(func(o *tools.ToolInvocationOut) {
		raw = append([]string(nil), o.ChangedFiles.Paths...)
		preOmitted = o.ChangedFiles.Omitted
		incomplete = o.ChangedFiles.Incomplete
	})
	if len(raw) == 0 {
		return nil, preOmitted, incomplete
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, absPath := range raw {
		display := commandDirDisplay(tc, absPath)
		if display == "" {
			continue
		}
		if _, dup := seen[display]; dup {
			continue
		}
		seen[display] = struct{}{}
		out = append(out, display)
	}
	return out, preOmitted, incomplete
}
