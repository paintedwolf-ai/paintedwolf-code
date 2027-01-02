package command

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// RecoverProgramPublications replays sealed output publication after restart.
func (r *ProgramRuntime) RecoverProgramPublications(ctx context.Context, outputDir func(context.Context, string) (string, error)) error {
	writesErr := r.Provenance.RecoverDirectWrites(ctx)
	if _, fault := bootrecovery.SplitItems(writesErr); fault != nil {
		return writesErr
	}
	publicationsErr := bootrecovery.EachPage(ctx, "command output", func(ctx context.Context, after string) ([]evidence.ProgramPublicationKey, error) {
		return r.Provenance.ListRecoverableProgramPublications(ctx, after, 64)
	}, func(key evidence.ProgramPublicationKey) string { return key.ProgramID }, func(ctx context.Context, key evidence.ProgramPublicationKey) error {
		return r.recoverProgramPublication(ctx, key, outputDir)
	})
	if _, fault := bootrecovery.SplitItems(publicationsErr); fault != nil {
		return errors.Join(writesErr, publicationsErr)
	}
	return errors.Join(writesErr, publicationsErr, recoverReleasingOutputs(ctx, r.Recorder, outputDir, r.sessionOutputs))
}

func recoverReleasingOutputs(
	ctx context.Context,
	recorder *invocation.SQLRecorder,
	outputDir func(context.Context, string) (string, error),
	connectOutputs func(context.Context, string, string) (*invocation.ProgramOutputRetention, error),
) error {
	if recorder == nil {
		return nil
	}
	sessions, err := recorder.ListReleasingOutputSessions(ctx)
	if err != nil {
		return err
	}
	return bootrecovery.Each(ctx, "chat", sessions, bootrecovery.Self, func(ctx context.Context, sessionID string) error {
		dir, err := outputDir(ctx, sessionID)
		if err != nil {
			return err
		}
		_, err = connectOutputs(ctx, sessionID, dir)
		return err
	})
}

func (r *ProgramRuntime) recoverProgramPublication(ctx context.Context, key evidence.ProgramPublicationKey, outputDir func(context.Context, string) (string, error)) error {
	if key.State == "preparing" {
		return r.Provenance.AbandonProgramPublication(ctx, key.SessionID, key.ProgramID)
	}
	if err := r.Provenance.CommitProgramPublication(ctx, key.SessionID, key.ProgramID); err != nil {
		return err
	}
	dir, err := outputDir(ctx, key.SessionID)
	if err != nil {
		return err
	}
	outputs, err := r.sessionOutputs(ctx, key.SessionID, dir)
	if err != nil {
		return err
	}
	damaged, err := materializeProgramOutputs(ctx, r.Recorder, outputs, key.SessionID, key.ProgramID, dir)
	if err != nil {
		return err
	}
	if damaged != "" {
		slog.WarnContext(ctx, "command output publication ended with damaged stored content", "program_id", key.ProgramID, "damaged", damaged)
		return r.Provenance.MarkProgramPublicationDamaged(ctx, key.SessionID, key.ProgramID, damaged)
	}
	return r.Provenance.MarkProgramPublicationMaterialized(ctx, key.SessionID, key.ProgramID)
}

func materializeProgramOutputs(ctx context.Context, recorder *invocation.SQLRecorder, outputs *invocation.ProgramOutputRetention, session, program, outputDir string) (string, error) {
	var after string
	var damaged []string
	var transientErr error
	recordErr := func(ref string, err error) {
		if errors.Is(err, blobstore.ErrCorruptStream) {
			damaged = append(damaged, fmt.Sprintf("%s: %v", ref, err))
		} else {
			transientErr = errors.Join(transientErr, err)
		}
	}
	for {
		files, err := recorder.ProgramOutputPublicationFiles(ctx, session, program, after)
		if err != nil {
			return "", err
		}
		if len(files) == 0 {
			if transientErr != nil {
				return "", transientErr
			}
			return strings.Join(damaged, "; "), nil
		}
		for _, file := range files {
			after = file.ID
			body, err := outputs.Open(ctx, session, program, file.Reference)
			if err != nil {
				if !errors.Is(err, invocation.ErrOutputReleased) {
					recordErr(file.Reference, err)
				}
				continue
			}
			output := scratch.CommandOutput{ProgramID: program, ExecutionID: file.ExecutionID, Stream: file.Stream}
			if err := errors.Join(scratch.PublishCommandOutput(outputDir, output, body.Reader), body.Reader.Close()); err != nil {
				recordErr(file.Reference, err)
			}
		}
	}
}

// commandStartBytes is what a command may reserve before its first byte of
// output is kept: a step for each of its streams, and one each for its source
// and its arguments.
const commandStartBytes = 4 * tooloutput.KeptStepBytes

// sessionOutputResources is what the outputs of one session share: its space on
// disk, and the memory that storing and reading them needs.
type sessionOutputResources struct {
	*toolcontract.ProgramMemory
	space     *outputspace.Space
	connectMu sync.Mutex
	outputs   *invocation.ProgramOutputRetention
}

// connect opens the store of these outputs on the session's folder, once.
func (s *sessionOutputResources) connect(ctx context.Context, recorder *invocation.SQLRecorder, blobs blobstore.Store, sessionID, outputDir string) (*invocation.ProgramOutputRetention, error) {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	if s.outputs != nil {
		return s.outputs, nil
	}
	outputs, err := invocation.NewProgramOutputRetention(ctx, recorder, blobs, sessionID, outputDir, s)
	if err != nil {
		return nil, err
	}
	if err := s.space.Connect(ctx, outputs.Remove); err != nil {
		return nil, err
	}
	s.outputs = outputs
	return outputs, nil
}

func (s *sessionOutputResources) ReserveProgramState(ctx context.Context, n int64) (func(), error) {
	release, err := s.ProgramMemory.ReserveProgramState(ctx, n)
	var limit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &limit) {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionState), Maximum: limit.Maximum, Observed: limit.Observed}
	}
	return release, err
}

func (s *sessionOutputResources) NewKeptHold() tooloutput.KeptHold {
	return &spaceKeptHold{hold: s.space.NewKeptHold()}
}

func (s *sessionOutputResources) NewSpillHold() tooloutput.SpillHold {
	return &spaceSpillHold{hold: s.space.NewRunningHold()}
}

type spaceKeptHold struct{ hold *outputspace.Hold }

func (h *spaceKeptHold) ReserveKept(ctx context.Context, part tooloutput.KeptPart, n int64) error {
	if part == tooloutput.KeptText {
		return spaceLimit(h.hold.ReserveText(ctx, n))
	}
	return spaceLimit(h.hold.ReserveEntry(ctx, n))
}

func (h *spaceKeptHold) ReserveFreeKept(ctx context.Context, part tooloutput.KeptPart, n int64) error {
	if part == tooloutput.KeptText {
		return spaceLimit(h.hold.ReserveFreeText(ctx, n))
	}
	return spaceLimit(h.hold.ReserveFreeEntry(ctx, n))
}

func (h *spaceKeptHold) Settle(commit func() error) error { return h.hold.Settle(commit) }
func (h *spaceKeptHold) Close()                           { h.hold.Close() }

type spaceSpillHold struct{ hold *outputspace.Hold }

func (h *spaceSpillHold) ReserveSpill(ctx context.Context, n int64) error {
	return spaceLimit(h.hold.ReserveRunning(ctx, n))
}

func (h *spaceSpillHold) ReserveFreeSpill(ctx context.Context, n int64) error {
	return spaceLimit(h.hold.ReserveFreeRunning(ctx, n))
}

func (h *spaceSpillHold) Close() { h.hold.Close() }

// outputReleased reports whether a file of the session's output folder made room
// for newer output.
func (s *sessionOutputResources) outputReleased(ctx context.Context, rel string) (bool, error) {
	output, ok := scratch.ParseCommandOutput(rel)
	if !ok {
		return false, nil
	}
	return s.space.Released(ctx, output.ProgramID, output.ExecutionID, output.Stream)
}

func spaceLimit(err error) error {
	var full *outputspace.LimitError
	if errors.As(err, &full) {
		return &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionSpill), Maximum: full.Maximum, Observed: full.Observed}
	}
	return err
}

// sessionOutputAccounts has one account for each session. Sessions never share a quota, so
// one session's output cannot starve another.
type sessionOutputAccounts struct {
	mu        sync.Mutex
	bySession map[string]*sessionOutputResources
}

func (r *ProgramRuntime) sessionResources(sessionID string) *sessionOutputResources {
	return r.accounts.of(r.Recorder, sessionID)
}

func (a *sessionOutputAccounts) of(recorder *invocation.SQLRecorder, sessionID string) *sessionOutputResources {
	a.mu.Lock()
	defer a.mu.Unlock()
	if resources, ok := a.bySession[sessionID]; ok {
		return resources
	}
	if a.bySession == nil {
		a.bySession = map[string]*sessionOutputResources{}
	}
	resources := newSessionOutputResources(recorder, sessionID)
	a.bySession[sessionID] = resources
	return resources
}

// newSessionOutputResources sizes a session's output account from the catalog's
// session limits. A catalog without them admits nothing.
func newSessionOutputResources(recorder *invocation.SQLRecorder, sessionID string) *sessionOutputResources {
	resources := &sessionOutputResources{
		space: recorder.OutputSpace(sessionID, outputspace.Limits{}),
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	catalog, catalogErr := toolcontract.ReadOnlyLanguageV1()
	if err != nil || catalogErr != nil {
		return resources
	}
	accounts := toolcontract.MemoryAccountLimits(catalog.Language.Limits)
	resources.space = recorder.OutputSpace(sessionID, outputspace.Limits{
		Total:  accounts[toolcontract.MemoryAccountSessionSpill].Maximum,
		Result: tooloutput.PublishedResultDiskBytes(languageSpillLimit(catalog.Language)),
		Start:  commandStartBytes,
	})
	// Reading one output, screening another and one program's working storage can
	// happen at once.
	limits.Working *= 3
	limits.State = accounts[toolcontract.MemoryAccountSessionState].Maximum
	resources.ProgramMemory, _ = toolcontract.NewProgramMemory(limits)
	return resources
}
