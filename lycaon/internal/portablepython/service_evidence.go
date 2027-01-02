package portablepython

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

// DenProjectionForSession projects a persisted execution for Den/Files
// inspection under the caller's ViewerScope through this Service's durable
// ReceiptSink.
func (s *Service) DenProjectionForSession(executionID string, scope pythonevidence.ViewerScope) (pythonevidence.PythonActivityProjection, error) {
	if s == nil {
		return pythonevidence.PythonActivityProjection{}, errors.New("portable python service is not initialized")
	}
	projector, ok := s.receiptSink.(interface {
		ProjectPersistedForDen(string, pythonevidence.ViewerScope) (pythonevidence.PythonActivityProjection, error)
	})
	if !ok || projector == nil {
		return pythonevidence.PythonActivityProjection{}, errors.New("durable receipt store does not support Den projection")
	}
	return projector.ProjectPersistedForDen(executionID, scope)
}

// ReadRetainedOutputForSession enforces fail-closed ViewerScope authorization
// and reads disk-backed retained output bytes through this Service's durable
// ReceiptSink and RetainedStreamPort.
func (s *Service) ReadRetainedOutputForSession(ctx context.Context, scope pythonevidence.ViewerScope, artifactID string) ([]byte, error) {
	if s == nil {
		return nil, errors.New("portable python service is not initialized")
	}
	reader, ok := s.receiptSink.(interface {
		ReadRetainedBytes(context.Context, pythonevidence.ViewerScope, string, pythonevidence.RetainedStreamPort) ([]byte, error)
	})
	if !ok || reader == nil {
		return nil, errors.New("durable receipt store does not support retained output reads")
	}
	return reader.ReadRetainedBytes(ctx, scope, artifactID, s.streamPort)
}

// PersistedAdmissionsForExecution loads durable LedgerAdmission records for
// executionID after enforcing fail-closed ViewerScope authorization.
func (s *Service) PersistedAdmissionsForExecution(executionID string, scope pythonevidence.ViewerScope) ([]pythonevidence.LedgerAdmission, error) {
	if s == nil {
		return nil, errors.New("portable python service is not initialized")
	}
	loader, ok := s.receiptSink.(interface {
		LoadAdmissionsForScope(string, pythonevidence.ViewerScope) ([]pythonevidence.LedgerAdmission, error)
	})
	if !ok || loader == nil {
		return nil, errors.New("durable receipt store does not support scoped admission queries")
	}
	return loader.LoadAdmissionsForScope(executionID, scope)
}

// finalizeResponse screens stdout/stderr/stop text for secrets, enforces the
// inline output budget (retaining overflow in RetainedArtifactStore), records
// execution/admission/document/publication evidence into pythonevidence. The
// evidence stays with the receipt: a program may read thousands of files.
func (s *Service) finalizeResponse(
	ctx context.Context,
	req ToolRequest,
	resp *ToolResponse,
	startedAt time.Time,
	memAdm *pythonadmission.MemoryEvidenceStore,
	memDoc *pythondocuments.EvidenceLog,
) {
	if resp == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = "default"
	}
	actor := strings.TrimSpace(req.Actor)
	if actor == "" {
		actor = "agent"
	}
	view := strings.TrimSpace(req.View)
	if view == "" {
		view = "workspace"
	}
	parentOpID := strings.TrimSpace(req.CallID)
	if parentOpID == "" {
		parentOpID = resp.ExecutionID
	}
	if startedAt.IsZero() {
		startedAt = s.clock.Now().UTC()
	}

	scope := pythonevidence.ViewerScope{
		Role:       pythonevidence.RoleCoordinator,
		SessionID:  sessionID,
		CheckoutID: req.CheckoutID,
		Actor:      actor,
		View:       view,
	}
	scr := s.executionScreener(ctx, req.HTTP.EchoScreen)
	recordPersistErr := func(step string, err error) {
		logPersistErr(ctx, scr, resp.ExecutionID, step, err)
	}
	s.screenResponseOutput(ctx, req, resp, scope, parentOpID, scr, memDoc)
	populateDatabaseRefusals(resp)

	submittedSource := req.Code
	if submittedSource == "" {
		submittedSource = req.SubmittedScript
	}
	if submittedSource == "" {
		submittedSource = req.Script
	}
	if submittedSource == "" {
		submittedSource = req.Module
	}
	execRec := pythonevidence.ExecutionRecord{
		ExecutionID:     resp.ExecutionID,
		CallID:          parentOpID,
		SessionID:       sessionID,
		CheckoutID:      req.CheckoutID,
		Actor:           actor,
		View:            view,
		Surface:         req.Surface,
		SubmittedSource: submittedSource,
		RuntimeImageID:  s.runtimeManifest.ImageID,
		StartedAt:       startedAt.UTC(),
	}
	var ledger *pythonevidence.ExecutionLedger
	if s.receiptSink != nil {
		prodLedger, err := pythonevidence.NewProductionExecutionLedger(ctx, execRec, scr, s.receiptSink, s.clock.Now)
		if err != nil {
			recordPersistErr("execution_start", err)
		} else {
			ledger = prodLedger
		}
	}
	if ledger == nil {
		ledger = pythonevidence.NewExecutionLedger(execRec, scr, s.clock.Now)
	}

	if memAdm != nil {
		for _, adm := range memAdm.Admissions() {
			recordPersistErr("admission", ledger.RecordAdmission(adm, parentOpID, nil))
		}
		for _, h := range memAdm.HTTPRecords() {
			recordPersistErr("http", ledger.RecordHTTP(h, parentOpID))
		}
		for _, pl := range memAdm.PreviewListeners() {
			_ = ledger.RecordPreviewListener(pl, parentOpID)
		}
		for _, sub := range memAdm.Subprocesses() {
			_ = ledger.RecordSubprocess(sub, parentOpID)
		}
	}
	if memDoc != nil {
		for _, r := range memDoc.Reads() {
			witnesses := 0
			if r.BytesDeliveredToGuest > 0 {
				witnesses = 1
			}
			_ = ledger.RecordDocumentRead(r, parentOpID, witnesses, nil, nil)
		}
		for _, ev := range memDoc.OverlayEvents() {
			_ = ledger.RecordOverlayEvent(ev, cmp.Or(ev.ParentOperationID, parentOpID), nil, nil)
		}
		for i, pub := range memDoc.Publications() {
			pubID := fmt.Sprintf("pub-%s-%d", resp.ExecutionID, i+1)
			recordPersistErr("publication", ledger.RecordPublication(pub, cmp.Or(pub.ParentOperationID, parentOpID), pubID, pythonevidence.AttributionPythonWorkspacePublication, nil, nil))
		}
	}

	if resp.Stdout != "" || resp.RetainedStdoutArtifactID != "" {
		ledger.RecordDerivedOutput("stdout", resp.Stdout, resp.RetainedStdoutArtifactID)
		ledger.RecordScreenedModelOutput(resp.Stdout)
	}
	if resp.Stderr != "" || resp.RetainedStderrArtifactID != "" {
		ledger.RecordDerivedOutput("stderr", resp.Stderr, resp.RetainedStderrArtifactID)
	}
	recordPersistErr("completion", ledger.RecordCompletion(resp.CleanCompletion, resp.ExitCode, resp.Stop))

	if receiptStore := s.ReceiptStore(); receiptStore != nil && strings.TrimSpace(req.SessionID) != "" {
		var reads []pythondocuments.DocumentReadRecord
		var pubs []pythondocuments.PublicationRecord
		if memDoc != nil {
			reads = memDoc.Reads()
			pubs = memDoc.Publications()
		}
		var admissions []pythonadmission.AdmissionRecord
		var httpRecords []pythonadmission.HTTPRecord
		if memAdm != nil {
			admissions = memAdm.Admissions()
			httpRecords = memAdm.HTTPRecords()
		}
		receipt := pythonevidence.BuildReceipt(pythonevidence.ReceiptInput{
			Execution:    ledger.Execution(),
			Reads:        reads,
			Publications: pubs,
			Admissions:   admissions,
			HTTPRecords:  httpRecords,
		}, s.screener)
		if err := receiptStore.SavePythonReceipt(ctx, receipt); err != nil {
			recordPersistErr("receipt", fmt.Errorf("save python receipt: %w", err))
		} else {
			resp.ReceiptID = receipt.ExecutionID
		}
	}
}

func logPersistErr(ctx context.Context, scr pythonevidence.SecretScreener, executionID, step string, err error) {
	if err == nil {
		return
	}
	msg, _ := pythonevidence.ScreenText(scr, err.Error())
	slog.WarnContext(ctx, "portable python evidence persistence failed",
		"execution_id", executionID,
		"step", step,
		"error", msg,
	)
}

func (s *Service) effectiveInlineBudget(req ToolRequest) int {
	budget := req.InlineBudgetBytes
	if budget <= 0 {
		budget = s.inlineBudget
	}
	if budget <= 0 {
		budget = DefaultInlineBudgetBytes
	}
	return budget
}

func (s *Service) screenResponseOutput(ctx context.Context, req ToolRequest, resp *ToolResponse, scope pythonevidence.ViewerScope, parentOpID string, scr pythonevidence.SecretScreener, docs *pythondocuments.EvidenceLog) {
	budget := s.effectiveInlineBudget(req)
	resp.InlineBudgetBytes = budget

	if resp.StdoutCut {
		resp.Stdout = resp.Stdout[:scr.ScreenableEnd(resp.Stdout, len(resp.Stdout))]
	}
	if resp.StderrCut {
		resp.Stderr = resp.Stderr[:scr.ScreenableEnd(resp.Stderr, len(resp.Stderr))]
	}
	screenedStdout, redStdout := pythonevidence.ScreenText(scr, resp.Stdout)
	screenedStderr, redStderr := pythonevidence.ScreenText(scr, resp.Stderr)
	resp.UnresolvedPlaces = unresolvedPlaces(screenedStdout, screenedStderr, docs, scr)
	redactedTotal := redStdout + redStderr

	if !resp.OutsidePaths.Empty() {
		screenedOutside := resp.OutsidePaths.Clone()
		for _, samples := range [][]pythonruntime.OutsidePathSample{screenedOutside.Samples, screenedOutside.Looked} {
			for i := range samples {
				if samples[i].Withheld {
					samples[i].Path = ""
					continue
				}
				screenedPath, red := pythonevidence.ScreenText(scr, samples[i].Path)
				samples[i].Path = screenedPath
				redactedTotal += red
			}
		}
		resp.OutsidePaths = screenedOutside
	}

	if resp.Stop != nil && resp.Stop.Reason != "" {
		cp := *resp.Stop
		screenedReason, redStop := pythonevidence.ScreenText(scr, cp.Reason)
		cp.Reason = screenedReason
		redactedTotal += redStop
		resp.Stop = &cp
	}

	// A stream over the inline budget shows its start and its end; the whole of
	// it goes to RetainedArtifactStore.
	retainStream := func(stream, text string) string {
		if s.retainedStore == nil {
			return ""
		}
		summary, err := s.retainedStore.Put(ctx, pythonevidence.PutRequest{
			SessionID:         scope.SessionID,
			CheckoutID:        req.CheckoutID,
			Actor:             scope.Actor,
			View:              scope.View,
			ExecutionID:       resp.ExecutionID,
			ParentOperationID: parentOpID,
			Producer:          pythonevidence.ProducerPython,
			MediaType:         "text/plain",
			Data:              []byte(text),
		})
		if err != nil {
			logPersistErr(ctx, scr, resp.ExecutionID, "retained_"+stream, err)
			return ""
		}
		if persist, ok := s.receiptSink.(interface {
			PersistRetainedArtifact(context.Context, pythonevidence.RetainedArtifactSummary) error
		}); ok {
			if err := persist.PersistRetainedArtifact(ctx, summary); err != nil {
				logPersistErr(ctx, scr, resp.ExecutionID, "retained_"+stream+"_summary", err)
			}
		}
		return summary.ArtifactID
	}

	if len(screenedStdout) > budget {
		resp.StdoutTruncated = true
		resp.RetainedStdoutArtifactID = retainStream("stdout", screenedStdout)
		resp.Stdout = runeclamp.FitBytesMiddle(screenedStdout, budget)
	} else {
		resp.Stdout = screenedStdout
	}

	if len(screenedStderr) > budget {
		resp.StderrTruncated = true
		resp.RetainedStderrArtifactID = retainStream("stderr", screenedStderr)
		resp.Stderr = runeclamp.FitBytesMiddle(screenedStderr, budget)
	} else {
		resp.Stderr = screenedStderr
	}
	resp.RedactedCount = redactedTotal
}

func unresolvedPlaces(stdout, stderr string, docs *pythondocuments.EvidenceLog, scr pythonevidence.SecretScreener) []pythonruntime.ReferencePlace {
	var out []pythonruntime.ReferencePlace
	for _, stream := range []struct{ kind, text string }{{pythonruntime.ReferencePlaceStdout, stdout}, {pythonruntime.ReferencePlaceStderr, stderr}} {
		if count := len(secretmatch.ReferenceTokenIndexes(stream.text)); count > 0 {
			out = append(out, pythonruntime.ReferencePlace{Kind: stream.kind, Count: count})
		}
	}
	if docs != nil {
		for _, pub := range docs.Publications() {
			if pub.ReferenceCount > 0 {
				path, _ := pythonevidence.ScreenText(scr, pub.Target.RelPath)
				out = append(out, pythonruntime.ReferencePlace{Kind: pythonruntime.ReferencePlaceFile, Path: path, PathID: sha256.Sum256([]byte(pub.Target.RelPath)), Count: pub.ReferenceCount})
			}
		}
	}
	return out
}

func (s *Service) executionScreener(ctx context.Context, echo *secretcap.EchoScreen) pythonevidence.SecretScreener {
	scr := s.screener
	if active, ok := scr.(*pythonevidence.HostSecretScreener); ok {
		// The same classification snapshot screens durable records after the caller stops.
		scr = active.ForExecution(context.WithoutCancel(ctx))
	}
	if echo != nil {
		scr = runEvidenceScreen{echoScreener{echo}, scr}
	}
	return scr
}

// echoScreener counts a text that a run's echo screen rewrote as one redaction.
type echoScreener struct{ *secretcap.EchoScreen }

func (s echoScreener) ScreenText(text string) (string, int) {
	projected := s.ReferenceEchoes(text)
	if projected == text {
		return text, 0
	}
	return projected, 1
}

// runEvidenceScreen applies every screen of a run in order.
type runEvidenceScreen []pythonevidence.SecretScreener

func (s runEvidenceScreen) ScreenText(text string) (string, int) {
	total := 0
	for _, screen := range s {
		var count int
		text, count = screen.ScreenText(text)
		total += count
	}
	return text, total
}

// populateDatabaseRefusals copies deduplicated refused statements and commits
// onto the tool result in first-seen order with occurrence counts, omitting any
// refusal whose rendered text already stands whole in the shown output and
// reporting how many additional distinct refusals exceeded the inline budget.
func populateDatabaseRefusals(resp *ToolResponse) {
	if resp == nil || (len(resp.DatabaseEffects.Refusals) == 0 && resp.DatabaseEffects.OmittedRefusals == 0) {
		return
	}
	var out []DatabaseRefusal
	for _, ref := range resp.DatabaseEffects.Refusals {
		if ref.Text == "" {
			continue
		}
		if strings.Contains(resp.Stdout, ref.Text) || strings.Contains(resp.Stderr, ref.Text) {
			continue
		}
		count := ref.Count
		if count <= 0 {
			count = 1
		}
		out = append(out, DatabaseRefusal{
			Code:  ref.Code,
			Text:  ref.Text,
			Count: count,
		})
	}
	if len(out) == 0 && resp.DatabaseEffects.OmittedRefusals == 0 {
		resp.DatabaseRefusals = nil
		return
	}
	resp.DatabaseRefusals = &DatabaseRefusals{
		Entries: out,
		Omitted: resp.DatabaseEffects.OmittedRefusals,
	}
}

// ScreenableEnd returns an end that suits every screen, since where one stops can
// split what another finds.
func (s runEvidenceScreen) ScreenableEnd(text string, end int) int {
	for {
		before := end
		for _, screen := range s {
			end = screen.ScreenableEnd(text, end)
		}
		if end == before {
			return end
		}
	}
}
