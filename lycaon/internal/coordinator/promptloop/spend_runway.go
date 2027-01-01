package promptloop

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpendRunway reports proximity to the session spend ceiling.
type SpendRunway struct {
	Low        bool
	CeilingUSD float64
}

// SpendCeilingCheck reports a warning or permission for one final tool round.
type SpendCeilingCheck struct {
	Runway   SpendRunway
	SoftStop bool
}

// SpendRunwayNudge renders the first spend warning.
type SpendRunwayNudge func(ctx context.Context, sess *api.Session, reader prompts.Reader, ceilingUSD float64) HostNudge

// SpendSoftStopNudge renders instructions for the final tool round.
type SpendSoftStopNudge func(ctx context.Context, sess *api.Session, reader prompts.Reader) HostNudge

// spendCeilingDecision selects a warning, final tool round, or completed closeout.
type spendCeilingDecision struct {
	Runway   SpendRunway
	WindDown HostNudge
	Finished *PromptRunResult
}

// A spent coordinator may receive one final tool round before closeout; a
// worker round is fenced with no further model call.
func (l *turnNudges) applySpendCeiling(
	ctx context.Context,
	sess *api.Session,
	sessionID, profileID, userPrompt string,
	maxIter int,
	in PromptRunInput,
	st *promptLoopTurnState,
) (spendCeilingDecision, error) {
	var out spendCeilingDecision
	if l == nil || l.Deps.CheckSpendCeiling == nil {
		return out, nil
	}
	check, err := l.Deps.CheckSpendCeiling(ctx, sessionID, sess)
	if err == nil {
		out.Runway = check.Runway
		return out, nil
	}
	if !l.spendCeilingReached(err) {
		return out, err
	}
	if sess != nil && sess.IsWorkerChild() {
		st.turnEndedGuidanceReject = true
		out.Finished = &PromptRunResult{
			TurnTools:            st.turnTools,
			Reach:                st.requestReach(),
			TasksDispatchedCount: st.tasksDispatchedCount,
			Outcome:              promptresult.OutcomeSpendLimit,
		}
		return out, nil
	}
	if strings.TrimSpace(st.lastAssistantID) == "" {
		return out, err
	}
	if sess != nil && !st.spendSoftStopGranted && check.SoftStop && l.Deps.SpendSoftStopNudge != nil {
		out.WindDown = l.Deps.SpendSoftStopNudge(ctx, sess, turnReader(st))
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if !out.WindDown.Empty() {
			st.spendSoftStopGranted = true
			return out, nil
		}
	}
	closedHistory, aid, content, cerr := l.Closeout.runEarlyTurnCloseout(
		ctx, sess, sessionID, profileID, userPrompt, st.history, maxIter,
		TurnCloseoutSpendCeiling, "", false, in, st,
	)
	if cerr != nil {
		return out, cerr
	}
	if aid == "" {
		return out, err
	}
	st.history = closedHistory
	out.Finished = &PromptRunResult{
		LastAssistantID:      aid,
		LastOutputID:         st.output.id,
		LastAssistantContent: content,
		TurnTools:            st.turnTools,
		Reach:                st.requestReach(),
		TasksDispatchedCount: st.tasksDispatchedCount,
	}
	return out, nil
}
