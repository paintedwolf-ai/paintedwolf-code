package sweeps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	howlws "github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var databaseRecipes = map[string]successRecipe{
	"reviewSessionDatabase":        {prepare: sessionPrepareReviewDatabase},
	"reviewSessionDatabaseArchive": {prepare: sessionPrepareReviewDatabaseArchive},
	"listSessionInvestigations":    {prepare: sessionPrepareListInvestigations},
	"transferSessionInvestigation": {prepare: sessionPrepareTransferInvestigation},
}

var databaseTransferSeq atomic.Int64

type sessionDatabaseSeed struct {
	chat       string
	rootID     string
	jobID      string
	claimToken string
}

func sweepDatabaseBudget() (projectpaths.DatabaseBudget, error) {
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return projectpaths.DatabaseBudget{}, err
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	return projectpaths.DatabaseBudget{Memory: memory}, err
}

func sessionDatabaseFrame(ctx context.Context, s *conformanceSweep, chat string) (context.Context, *howlws.Frame, howlws.Entry, projectpaths.DatabaseBudget, error) {
	sess, err := s.host.Store.Sessions.Get(ctx, chat)
	if err != nil {
		return ctx, nil, howlws.Entry{}, projectpaths.DatabaseBudget{}, err
	}
	profile, err := s.host.Sessions.Manager.Profiles.PromptToolProfile(ctx, sess)
	if err != nil {
		return ctx, nil, howlws.Entry{}, projectpaths.DatabaseBudget{}, err
	}
	scoped := sandbox.WithSessionID(ctx, sess.ID)
	frame, err := s.host.Sessions.Manager.Workspace.DatabaseFrame(scoped, sess, profile)
	if err != nil {
		return scoped, nil, howlws.Entry{}, projectpaths.DatabaseBudget{}, err
	}
	if frame == nil || len(frame.Entries()) == 0 {
		return scoped, nil, howlws.Entry{}, projectpaths.DatabaseBudget{}, errors.New("session has no workspace database frame")
	}
	budget, err := sweepDatabaseBudget()
	if err != nil {
		return scoped, nil, howlws.Entry{}, projectpaths.DatabaseBudget{}, err
	}
	return scoped, frame, frame.Entries()[0], budget, nil
}

func sessionSeededDatabase(ctx context.Context, s *conformanceSweep, key string) (sessionDatabaseSeed, error) {
	return sessionOnce(s, key, func() (sessionDatabaseSeed, error) {
		chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		scoped, frame, entry, budget, err := sessionDatabaseFrame(ctx, s, chat)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		in, err := frame.ReviewOperand(entry, budget, true)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		in.Stdout = io.Discard
		in.Stderr = io.Discard
		in.Args = append(in.Args, "BEGIN; CREATE TABLE alpha(i); INSERT INTO alpha VALUES(1); CREATE TABLE beta(i); INSERT INTO beta VALUES(2); COMMIT;")
		in.OperationID = uuid.NewString()
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		if _, err := shell.Run(scoped, in); err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("seed workspace database: %w", err)
		}
		return sessionDatabaseSeed{chat: chat, rootID: entry.RootID()}, nil
	})
}

func sessionSeededInvestigation(ctx context.Context, s *conformanceSweep) (sessionDatabaseSeed, error) {
	return sessionOnce(s, "database-investigation", func() (sessionDatabaseSeed, error) {
		t, err := hostRecipeT(s)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		// Keep the active investigation worker on a project of its own so it
		// never marks the shared fixture project root busy.
		dir := s.host.ProjectDir(t, hostRecipeID("conformance-investigation"))
		body, err := json.Marshal(map[string]any{"roots": []any{map[string]any{"path": dir}}})
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		created, err := s.prerequisite(ctx, "createProject", successInputs{body: body, contentType: sessionJSONType})
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		var proj wire.Project
		if raw, err := json.Marshal(created); err != nil || json.Unmarshal(raw, &proj) != nil || len(proj.Roots) == 0 {
			return sessionDatabaseSeed{}, fmt.Errorf("the investigation project has no root: %v", created)
		}
		chat, err := sessionNewChat(ctx, s, proj.ID, string(wire.SessionPostureBuild))
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		scoped, frame, entry, budget, err := sessionDatabaseFrame(ctx, s, chat)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		in, err := frame.ReviewOperand(entry, budget, true)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		in.Stdout = io.Discard
		in.Stderr = io.Discard
		in.Args = append(in.Args, "BEGIN; CREATE TABLE alpha(i); INSERT INTO alpha VALUES(1); CREATE TABLE beta(i); INSERT INTO beta VALUES(2); COMMIT;")
		in.OperationID = uuid.NewString()
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		if _, err := shell.Run(scoped, in); err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("seed investigation workspace database: %w", err)
		}
		seed := sessionDatabaseSeed{chat: chat, rootID: entry.RootID()}
		parent, err := s.host.Store.Sessions.Get(ctx, seed.chat)
		if err != nil {
			return sessionDatabaseSeed{}, err
		}
		child, err := s.host.Store.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer"})
		if err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("create investigation child session: %w", err)
		}
		id, err := s.host.Workers.Queue.EnqueueWithProjectID(ctx, proj.ID, wire.WorkerTask{
			ParentSessionID: seed.chat,
			AgentType:       "implementer",
			Brief:           "conformance investigation",
			Prompt:          "conformance investigation",
			ExecutionTarget: wire.ExecutionTargetLocal,
		})
		if err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("enqueue investigation worker: %w", err)
		}
		claimed, err := s.host.Workers.Queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       proj.ID,
			ClaimedBy:       "conformance-runner",
			ExecutionTarget: wire.ExecutionTargetLocal,
		})
		if err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("claim investigation worker: %w", err)
		}
		if claimed == nil {
			return sessionDatabaseSeed{}, errors.New("claim investigation worker: no task claimed")
		}
		if claimed.ID != id {
			return sessionDatabaseSeed{}, fmt.Errorf("claimed worker %s instead of investigation worker %s", claimed.ID, id)
		}
		if err := s.host.Workers.Queue.SetChildSessionID(ctx, id, child.ID); err != nil {
			return sessionDatabaseSeed{}, fmt.Errorf("bind investigation child session: %w", err)
		}
		seed.jobID = id
		seed.claimToken = claimed.ClaimToken
		return seed, nil
	})
}

func sessionPrepareReviewDatabase(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	seed, err := sessionSeededDatabase(ctx, s, "database-review")
	if err != nil {
		return successInputs{}, err
	}
	scoped, frame, entry, budget, err := sessionDatabaseFrame(ctx, s, seed.chat)
	if err != nil {
		return successInputs{}, err
	}
	in, err := frame.ReviewOperand(entry, budget, false)
	if err != nil {
		return successInputs{}, err
	}
	meta, err := shell.Inspect(scoped, in)
	if err != nil {
		return successInputs{}, fmt.Errorf("inspect database for review: %w", err)
	}
	_ = frame.WriteGate(entry, nil, nil).Admit(scoped, shell.Write{
		RootID:      entry.Key,
		SQL:         "DELETE FROM alpha",
		Digest:      uuid.NewString(),
		Generation:  meta.Generation,
		Objects:     []string{"alpha"},
		PriorRows:   map[string]int64{"alpha": 1},
		Effects:     map[string]schema.WriteEffect{"alpha": schema.EffectDeleteAll},
		Destructive: true,
	})
	pending, err := frame.PendingWrites(scoped, entry, meta.Generation, budget)
	if err != nil {
		return successInputs{}, fmt.Errorf("pending database write challenges: %w", err)
	}
	if len(pending) == 0 {
		return successInputs{}, errors.New("pending database write challenges: none recorded")
	}
	challenge := pending[len(pending)-1]
	return sessionJSON(map[string]string{"id": seed.chat}, map[string]any{
		"root_id":     seed.rootID,
		"proposal_id": challenge.ID,
		"digest":      challenge.Digest,
		"action":      "authorize",
	}), nil
}

func sessionPrepareReviewDatabaseArchive(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	chat, err := sessionNewChat(ctx, s, s.fixture.project.ID, string(wire.SessionPostureBuild))
	if err != nil {
		return successInputs{}, err
	}
	scoped, frame, entry, budget, err := sessionDatabaseFrame(ctx, s, chat)
	if err != nil {
		return successInputs{}, err
	}
	rootID := entry.RootID()
	seedIn, err := frame.ReviewOperand(entry, budget, true)
	if err != nil {
		return successInputs{}, err
	}
	seedIn.Stdout = io.Discard
	seedIn.Stderr = io.Discard
	seedIn.Args = append(seedIn.Args, "BEGIN; CREATE TABLE alpha(i); INSERT INTO alpha VALUES(1); CREATE TABLE beta(i); INSERT INTO beta VALUES(2); COMMIT;")
	seedIn.OperationID = uuid.NewString()
	seedIn.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	if _, err := shell.Run(scoped, seedIn); err != nil {
		return successInputs{}, fmt.Errorf("seed archive database: %w", err)
	}
	in, err := frame.ReviewOperand(entry, budget, false)
	if err != nil {
		return successInputs{}, err
	}
	srcMeta, err := shell.Inspect(scoped, in)
	if err != nil {
		return successInputs{}, fmt.Errorf("inspect source database for archive: %w", err)
	}
	exportOpID := uuid.NewString()
	exportInspectRaw, err := s.prerequisite(ctx, "reviewSessionDatabaseArchive", sessionJSON(map[string]string{"id": chat}, map[string]any{
		"root_id":      rootID,
		"action":       "export",
		"mode":         "inspect",
		"generation":   srcMeta.Generation,
		"table":        "alpha",
		"operation_id": exportOpID,
		"digest":       "",
		"image":        "",
	}))
	if err != nil {
		return successInputs{}, fmt.Errorf("archive export inspect: %w", err)
	}
	var exportInspect wire.DatabaseArchiveResult
	if raw, err := json.Marshal(exportInspectRaw); err != nil || json.Unmarshal(raw, &exportInspect) != nil || exportInspect.Digest == "" {
		return successInputs{}, fmt.Errorf("decode archive export inspect: %v", exportInspectRaw)
	}
	exportApplyRaw, err := s.prerequisite(ctx, "reviewSessionDatabaseArchive", sessionJSON(map[string]string{"id": chat}, map[string]any{
		"root_id":      rootID,
		"action":       "export",
		"mode":         "apply",
		"generation":   srcMeta.Generation,
		"table":        "alpha",
		"operation_id": exportOpID,
		"digest":       exportInspect.Digest,
		"image":        "",
	}))
	if err != nil {
		return successInputs{}, fmt.Errorf("archive export apply: %w", err)
	}
	var exportApply wire.DatabaseArchiveResult
	if raw, err := json.Marshal(exportApplyRaw); err != nil || json.Unmarshal(raw, &exportApply) != nil || exportApply.Image == "" {
		return successInputs{}, fmt.Errorf("decode archive export apply: %v", exportApplyRaw)
	}
	// Drop alpha in the same session so the archive seal matches and import is non-destructive.
	dropIn, err := frame.ReviewOperand(entry, budget, true)
	if err != nil {
		return successInputs{}, err
	}
	dropIn.Stdout = io.Discard
	dropIn.Stderr = io.Discard
	dropIn.Args = append(dropIn.Args, "BEGIN; DROP TABLE alpha; COMMIT;")
	dropIn.OperationID = uuid.NewString()
	dropIn.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	if _, err := shell.Run(scoped, dropIn); err != nil {
		return successInputs{}, fmt.Errorf("drop table before archive import: %w", err)
	}
	dstInspectIn, err := frame.ReviewOperand(entry, budget, false)
	if err != nil {
		return successInputs{}, err
	}
	dstMeta, err := shell.Inspect(scoped, dstInspectIn)
	if err != nil {
		return successInputs{}, fmt.Errorf("inspect database before archive import: %w", err)
	}
	importOpID := uuid.NewString()
	importInspectRaw, err := s.prerequisite(ctx, "reviewSessionDatabaseArchive", sessionJSON(map[string]string{"id": chat}, map[string]any{
		"root_id":      rootID,
		"action":       "import",
		"mode":         "inspect",
		"generation":   dstMeta.Generation,
		"table":        "",
		"operation_id": importOpID,
		"digest":       "",
		"image":        exportApply.Image,
	}))
	if err != nil {
		return successInputs{}, fmt.Errorf("archive import inspect: %w", err)
	}
	var importInspect wire.DatabaseArchiveResult
	if raw, err := json.Marshal(importInspectRaw); err != nil || json.Unmarshal(raw, &importInspect) != nil || importInspect.Digest == "" {
		return successInputs{}, fmt.Errorf("decode archive import inspect: %v", importInspectRaw)
	}
	return sessionJSON(map[string]string{"id": chat}, map[string]any{
		"root_id":      rootID,
		"action":       "import",
		"mode":         "apply",
		"generation":   dstMeta.Generation,
		"table":        "",
		"operation_id": importOpID,
		"digest":       importInspect.Digest,
		"image":        exportApply.Image,
	}), nil
}

func sessionPrepareListInvestigations(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	seed, err := sessionSeededInvestigation(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	if ok, err := s.host.Workers.Queue.RenewClaim(ctx, seed.jobID, seed.claimToken); err != nil || !ok {
		return successInputs{}, fmt.Errorf("renew investigation worker claim: ok=%v err=%w", ok, err)
	}
	return successInputs{
		params: map[string]string{"id": seed.chat},
		query:  map[string]string{"root_id": seed.rootID},
	}, nil
}

func sessionPrepareTransferInvestigation(ctx context.Context, s *conformanceSweep, _ *conformanceOp) (successInputs, error) {
	seed, err := sessionSeededInvestigation(ctx, s)
	if err != nil {
		return successInputs{}, err
	}
	if ok, err := s.host.Workers.Queue.RenewClaim(ctx, seed.jobID, seed.claimToken); err != nil || !ok {
		return successInputs{}, fmt.Errorf("renew investigation worker claim: ok=%v err=%w", ok, err)
	}
	listed, err := s.prerequisite(ctx, "listSessionInvestigations", successInputs{
		params: map[string]string{"id": seed.chat},
		query:  map[string]string{"root_id": seed.rootID},
	})
	if err != nil {
		return successInputs{}, err
	}
	raw, err := json.Marshal(listed)
	if err != nil {
		return successInputs{}, err
	}
	var opts wire.InvestigationOptions
	if err := json.Unmarshal(raw, &opts); err != nil || len(opts.Offers) == 0 {
		return successInputs{}, fmt.Errorf("listSessionInvestigations returned no offers: %v", listed)
	}
	offer := opts.Offers[0]
	return sessionJSON(map[string]string{"id": seed.chat}, map[string]any{
		"root_id":      seed.rootID,
		"owner":        offer.Owner,
		"digest":       offer.Digest,
		"action":       "copy",
		"operation_id": uuid.NewString(),
		"destination":  fmt.Sprintf("copied_%d", databaseTransferSeq.Add(1)),
		"adopt":        offer.Adopt,
	}), nil
}
