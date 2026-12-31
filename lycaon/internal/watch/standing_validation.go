package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/hostzone"

	"fmt"
	"math"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparedStandingInput struct {
	ProjectID        string
	Name             string
	Prompt           string
	Conditions       []awaitstore.Condition
	Gate             *awaitstore.Condition
	MinGapMinutes    int
	Target           StandingTarget
	WorkflowID       string
	ModelID          string
	RunSpendLimitUSD float64
	AllowUnpriced    bool
	DailyRunCap      int
	TimeZone         string
	Authority        Authority
}

func requireStandingProjectID(raw string) (string, error) {
	projectID := strings.TrimSpace(raw)
	if projectID == "" {
		return "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: "project_id", Message: "project_id is required"}
	}
	return projectID, nil
}

func standingScheduleStillLive(ctx context.Context, q db.DBTX, sw StandingWatch, now time.Time) bool {
	if len(sw.Conditions) == 0 {
		return false
	}
	for _, c := range sw.Conditions {
		if !watchkind.Is(c.Kind, watchkind.IsScheduled) {
			return true
		}
	}
	after := now.UTC()
	if reg, err := loadRegistrationByIDTx(ctx, q, sw.WatchID); err == nil {
		if last, err := time.Parse(time.RFC3339Nano, reg.Cursors[standingLastEvalCursorKey]); err == nil && last.After(after) {
			after = last
		}
	}
	next, err := PreviewStandingSchedule(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, after, 1)
	return err == nil && len(next) > 0
}

func normalizeStandingInput(ctx context.Context, e *StandingEngine, in StandingWatchInput, now time.Time) (preparedStandingInput, error) {
	return normalizeStandingInputWithOptions(ctx, e, in, now, false)
}

func normalizeStandingInputWithOptions(ctx context.Context, e *StandingEngine, in StandingWatchInput, now time.Time, allowInheritedElapsedAt bool) (preparedStandingInput, error) {
	projectID, err := requireStandingProjectID(in.ProjectID)
	if err != nil {
		return preparedStandingInput{}, err
	}
	name := strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(name); n < api.CreateStandingWatchRequestNameMinLength || n > api.CreateStandingWatchRequestNameMaxLength {
		return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "name", Message: fmt.Sprintf("name must be %d to %d characters", api.CreateStandingWatchRequestNameMinLength, api.CreateStandingWatchRequestNameMaxLength)}
	}
	prompt := strings.TrimSpace(in.Prompt)
	if n := utf8.RuneCountInString(prompt); n < api.CreateStandingWatchRequestPromptMinLength || n > api.CreateStandingWatchRequestPromptMaxLength {
		return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "prompt", Message: fmt.Sprintf("prompt must be %d to %d characters", api.CreateStandingWatchRequestPromptMinLength, api.CreateStandingWatchRequestPromptMaxLength)}
	}
	if len(in.Conditions) < api.CreateStandingWatchRequestConditionsMinItems || len(in.Conditions) > api.CreateStandingWatchRequestConditionsMaxItems {
		return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "conditions", Message: fmt.Sprintf("conditions must contain %d to %d items", api.CreateStandingWatchRequestConditionsMinItems, api.CreateStandingWatchRequestConditionsMaxItems)}
	}

	auth, err := ProjectAuthority(ctx, e.store.db, projectID)
	if err != nil {
		return preparedStandingInput{}, err
	}
	defWorkflow, defModel, defTZ := lookupProjectDefaults(ctx, e, auth.RootPaths)
	tz := strings.TrimSpace(in.TimeZone)
	if tz == "" {
		tz = defTZ
	}
	tz = hostzone.Resolve(tz)
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "time_zone", Message: "time_zone must be a valid IANA zone"}
	}

	allTimers := true
	normConds := make([]awaitstore.Condition, len(in.Conditions))
	for i, c := range in.Conditions {
		nc, cErr := validateStandingConditionWithOptions(fmt.Sprintf("conditions[%d]", i), c, auth, tz, loc, now, allowInheritedElapsedAt)
		if cErr != nil {
			return preparedStandingInput{}, cErr
		}
		if !watchkind.Is(nc.Kind, watchkind.IsScheduled) {
			allTimers = false
		}
		normConds[i] = nc
	}

	var normGate *awaitstore.Condition
	if in.Gate != nil {
		if !allTimers {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate", Message: "gate is allowed only when every condition is a timer"}
		}
		if in.Gate.Kind != "git_ref" && in.Gate.Kind != "file_change" {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "gate.kind", Message: "gate must be git_ref or file_change"}
		}
		gc, gErr := validateStandingCondition("gate", *in.Gate, auth, tz, loc, now)
		if gErr != nil {
			return preparedStandingInput{}, gErr
		}
		normGate = &gc
	}

	minGap := DefaultMinGapMinutes
	if in.MinGapMinutes != nil {
		minGap = *in.MinGapMinutes
		if minGap < api.CreateStandingWatchRequestMinGapMinutesMin || minGap > api.CreateStandingWatchRequestMinGapMinutesMax {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "min_gap_minutes", Message: fmt.Sprintf("min_gap_minutes must be between %d and %d", api.CreateStandingWatchRequestMinGapMinutesMin, api.CreateStandingWatchRequestMinGapMinutesMax)}
		}
	}

	target := StandingTarget{Kind: api.StandingWatchTargetKindNewChat}
	if in.Target != nil {
		target.Kind = api.StandingWatchTargetKind(strings.TrimSpace(string(in.Target.Kind)))
		target.SessionID = strings.TrimSpace(in.Target.SessionID)
	}
	switch target.Kind {
	case api.StandingWatchTargetKindNewChat:
		if target.SessionID != "" {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.session_id", Message: "new_chat target must not set session_id"}
		}
	case api.StandingWatchTargetKindExistingChat:
		if target.SessionID == "" {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.session_id", Message: "existing_chat target requires session_id"}
		}
		exists, _, tErr := checkSessionTarget(ctx, e, projectID, target.SessionID)
		if tErr != nil {
			return preparedStandingInput{}, tErr
		}
		if !exists {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.session_id", Message: "existing_chat session must belong to the same project"}
		}
	default:
		return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "target.kind", Message: "target.kind must be new_chat or existing_chat"}
	}

	workflowID := strings.TrimSpace(in.WorkflowID)
	if workflowID == "" && target.Kind == api.StandingWatchTargetKindNewChat {
		workflowID = defWorkflow
	}
	modelID := ""
	if in.ModelID != nil {
		modelID = strings.TrimSpace(*in.ModelID)
	}
	if target.Kind == api.StandingWatchTargetKindExistingChat {
		if modelID != "" || (workflowID != "" && workflowID != api.DefaultWorkflowID) {
			return preparedStandingInput{}, invalidField("target", "an existing chat uses its own model and workflow")
		}
		workflowID = api.DefaultWorkflowID
	}
	if workflowID == "" {
		workflowID = api.DefaultWorkflowID
	}

	spendLimit := DefaultRunSpendLimitUSD
	if in.RunSpendLimitUSD != nil {
		spendLimit = *in.RunSpendLimitUSD
		if math.IsNaN(spendLimit) || spendLimit < minRunSpendLimitUSD || spendLimit > maxRunSpendLimitUSD {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "run_spend_limit_usd", Message: fmt.Sprintf("run_spend_limit_usd must be between %.2f and %.2f", minRunSpendLimitUSD, maxRunSpendLimitUSD)}
		}
	}
	allowUnpriced := false
	if in.AllowUnpriced != nil {
		allowUnpriced = *in.AllowUnpriced
	}
	if _, err := resolveStandingExecution(ctx, e, StandingWatch{ProjectID: projectID, Target: target, WorkflowID: workflowID, ModelID: modelID, AllowUnpriced: allowUnpriced, Authority: auth}, defModel); err != nil {
		return preparedStandingInput{}, err
	}

	dailyCap := DefaultDailyRunCap
	if in.DailyRunCap != nil {
		dailyCap = *in.DailyRunCap
		if dailyCap < api.CreateStandingWatchRequestDailyRunCapMin || dailyCap > api.CreateStandingWatchRequestDailyRunCapMax {
			return preparedStandingInput{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "daily_run_cap", Message: fmt.Sprintf("daily_run_cap must be between %d and %d", api.CreateStandingWatchRequestDailyRunCapMin, api.CreateStandingWatchRequestDailyRunCapMax)}
		}
	}

	return preparedStandingInput{
		ProjectID: projectID, Name: name, Prompt: prompt, Conditions: normConds, Gate: normGate,
		MinGapMinutes: minGap, Target: target, WorkflowID: workflowID, ModelID: modelID,
		RunSpendLimitUSD: spendLimit, AllowUnpriced: allowUnpriced, DailyRunCap: dailyCap,
		TimeZone: tz, Authority: auth,
	}, nil
}

func validateStandingCondition(prefix string, c awaitstore.Condition, auth Authority, defaultTZ string, defaultLoc *time.Location, now time.Time) (awaitstore.Condition, error) {
	return validateStandingConditionWithOptions(prefix, c, auth, defaultTZ, defaultLoc, now, false)
}

func validateStandingConditionWithOptions(prefix string, c awaitstore.Condition, auth Authority, defaultTZ string, defaultLoc *time.Location, now time.Time, allowInheritedElapsedAt bool) (awaitstore.Condition, error) {
	switch strings.TrimSpace(c.Kind) {
	case "timer":
		if tz := strings.TrimSpace(c.TimeZone); tz != "" && tz != defaultTZ {
			return awaitstore.Condition{}, invalidField(prefix+".time_zone", "choose one time zone for the standing watch")
		}
		if c.DelayMS != 0 {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".delay_ms", Message: "standing watch timers use every_minutes, at, or calendar"}
		}
		modes := boolToInt(c.EveryMinutes != 0) + boolToInt(strings.TrimSpace(c.At) != "") + boolToInt(c.Calendar != nil)
		if modes != 1 {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix, Message: "standing watch timer requires exactly one of every_minutes, at, or calendar"}
		}
		out := awaitstore.Condition{Kind: "timer"}
		if c.EveryMinutes != 0 {
			if c.EveryMinutes < api.WatchConditionEveryMinutesMin || c.EveryMinutes > api.WatchConditionEveryMinutesMax {
				return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".every_minutes", Message: fmt.Sprintf("every_minutes must be between %d and %d", api.WatchConditionEveryMinutesMin, api.WatchConditionEveryMinutesMax)}
			}
			out.EveryMinutes = c.EveryMinutes
			return out, nil
		}
		out.TimeZone = defaultTZ
		if strings.TrimSpace(c.At) != "" {
			atInstant, err := resolveTimerAtInstant(strings.TrimSpace(c.At), defaultLoc)
			if err != nil {
				return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".at", Message: "at must be YYYY-MM-DDTHH:MM or RFC 3339"}
			}
			if !allowInheritedElapsedAt && atInstant.Before(now.Truncate(time.Minute).Add(time.Minute)) {
				return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".at", Message: "at must be at least one minute ahead"}
			}
			out.At = strings.TrimSpace(c.At)
			return out, nil
		}
		calSpec, err := normalizeStandingCalendar(prefix+".calendar", *c.Calendar)
		if err != nil {
			return awaitstore.Condition{}, err
		}
		out.Calendar = &calSpec
		return out, nil

	case "git_ref":
		root, ref := strings.TrimSpace(c.Root), strings.Trim(c.Ref, " \t\r\n")
		if root == "" {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".root", Message: "git_ref requires root"}
		}
		grant, ok := resolveWatchRootGrant(auth, root)
		if !ok {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".root", Message: "unauthorized root label"}
		}
		root = grant.RootID
		if !git.FullReference(ref) {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".ref", Message: "git_ref requires a full ref beginning refs/"}
		}
		return awaitstore.Condition{Kind: "git_ref", Root: root, Ref: ref}, nil

	case "file_change":
		if c.IncludeOwn {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".include_own", Message: "standing watch file_change does not accept include_own"}
		}
		root, rel := strings.TrimSpace(c.Root), strings.TrimSpace(c.Path)
		if root == "" || rel == "" {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".path", Message: "file_change requires root and path"}
		}
		if _, err := cleanRelativeWatchPath(prefix+".path", rel, true); err != nil {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".path", Message: "file_change path must be root-relative"}
		}
		grant, ok := resolveWatchRootGrant(auth, root)
		if !ok {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".root", Message: "unauthorized root label"}
		}
		root = grant.RootID
		glob := strings.TrimSpace(c.Glob)
		if len(glob) > 256 {
			return awaitstore.Condition{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: prefix + ".glob", Message: "glob exceeds 256 characters"}
		}
		return awaitstore.Condition{Kind: "file_change", Root: root, Path: path.Clean(rel), Glob: glob}, nil

	default:
		return awaitstore.Condition{}, &ValidationError{
			Code:    policycode.WatchConditionInvalid,
			Field:   prefix + ".kind",
			Message: "standing watches accept only timer, git_ref, and file_change conditions",
		}
	}
}

func normalizeStandingCalendar(field string, spec awaitstore.CalendarSpec) (awaitstore.CalendarSpec, error) {
	if len(spec.Days) < 1 || len(spec.Days) > 7 {
		return awaitstore.CalendarSpec{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: field + ".days", Message: "calendar.days must contain 1 to 7 entries"}
	}
	if len(spec.Times) < 1 || len(spec.Times) > 8 {
		return awaitstore.CalendarSpec{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: field + ".times", Message: "calendar.times must contain 1 to 8 HH:MM entries"}
	}
	seenDays := map[string]bool{}
	days := make([]string, 0, len(spec.Days))
	for _, d := range spec.Days {
		d = strings.ToLower(strings.TrimSpace(d))
		if (!calendarDayGroup(d) && !calendarWeekday(d)) || seenDays[d] {
			return awaitstore.CalendarSpec{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: field + ".days", Message: "invalid or duplicate calendar day"}
		}
		seenDays[d] = true
		days = append(days, d)
	}
	if (seenDays[calendarEveryDay] || seenDays[calendarWeekdays]) && len(days) > 1 {
		return awaitstore.CalendarSpec{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: field + ".days", Message: "every_day and weekdays cannot be combined with other days"}
	}
	seenTimes := map[string]bool{}
	times := make([]string, 0, len(spec.Times))
	for _, tm := range spec.Times {
		tm = strings.TrimSpace(tm)
		if !isValidHHMM(tm) || seenTimes[tm] {
			return awaitstore.CalendarSpec{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: field + ".times", Message: "each calendar time must be a distinct HH:MM value"}
		}
		seenTimes[tm] = true
		times = append(times, tm)
	}
	return awaitstore.CalendarSpec{Days: days, Times: times}, nil
}

func isValidHHMM(tm string) bool {
	if len(tm) != 5 || tm[2] != ':' {
		return false
	}
	if !isASCIIDigit(tm[0]) || !isASCIIDigit(tm[1]) || !isASCIIDigit(tm[3]) || !isASCIIDigit(tm[4]) {
		return false
	}
	hh := int(tm[0]-'0')*10 + int(tm[1]-'0')
	mm := int(tm[3]-'0')*10 + int(tm[4]-'0')
	return hh <= 23 && mm <= 59
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func insertStandingWatchTx(
	ctx context.Context,
	tx *sql.Tx,
	ownerPersonID string,
	in preparedStandingInput,
	cursors map[string]string,
	gateBaselineJSON string,
	keptFrom *StandingKeptFrom,
	now time.Time,
) (string, error) {
	if err := checkUniqueStandingNameTx(ctx, tx, in.ProjectID, in.Name, ""); err != nil {
		return "", err
	}
	watchID := uuid.NewString()
	condBytes, err := json.Marshal(in.Conditions)
	if err != nil {
		return "", err
	}
	authBytes, err := json.Marshal(in.Authority)
	if err != nil {
		return "", err
	}
	cursorBytes, err := json.Marshal(cursors)
	if err != nil {
		return "", err
	}
	targetBytes, err := json.Marshal(in.Target)
	if err != nil {
		return "", err
	}
	var gateStr, keptSess, keptHandle string
	if in.Gate != nil {
		gb, gErr := json.Marshal(in.Gate)
		if gErr != nil {
			return "", gErr
		}
		gateStr = string(gb)
	}
	if keptFrom != nil {
		keptSess, keptHandle = keptFrom.SessionID, keptFrom.Handle
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)

	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_registrations (
		watch_id, project_id, owner_kind, session_id, worker_job_id, owner_person_id,
		handle, seq, conditions_json, authority_json, cursors_json,
		delivery, repeat, expires_at, state, revision, created_at, updated_at
	) VALUES (?, ?, 'person', NULL, NULL, ?, ?, 0, ?, ?, ?, 'run', 1, NULL, 'enabled', 1, ?, ?)`,
		watchID, in.ProjectID, ownerPersonID, watchID,
		string(condBytes), string(authBytes), string(cursorBytes), nowStr, nowStr); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO standing_watch_settings (
		watch_id, project_id, name, name_folded, prompt, gate_json, gate_baseline_json,
		min_gap_minutes, target_json, workflow_id, model_id, run_spend_limit_usd,
		allow_unpriced, daily_run_cap, time_zone, interval_anchor,
		kept_from_session_id, kept_from_handle
	) VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''))`,
		watchID, in.ProjectID, in.Name, foldStandingName(in.Name), in.Prompt, gateStr, gateBaselineJSON,
		in.MinGapMinutes, string(targetBytes), in.WorkflowID, in.ModelID, in.RunSpendLimitUSD,
		boolToInt(in.AllowUnpriced), in.DailyRunCap, in.TimeZone, nowStr, keptSess, keptHandle); err != nil {
		return "", db.UniqueConflict(err)
	}
	return watchID, nil
}

func applyReplacesKeepTx(
	ctx context.Context,
	tx *sql.Tx,
	actorPersonID string,
	in preparedStandingInput,
	basis StandingWatch,
	cursors map[string]string,
	gateBaselineJSON string,
	now time.Time,
) (int, error) {
	if err := extendBillingDayTx(ctx, tx, basis, in.TimeZone, now); err != nil {
		return 0, err
	}
	replacesID, ownerID, curState, curRev := basis.WatchID, basis.OwnerPersonID, string(basis.State), basis.Revision
	authBytes, err := json.Marshal(in.Authority)
	if err != nil {
		return 0, err
	}
	if err := checkUniqueStandingNameTx(ctx, tx, in.ProjectID, in.Name, replacesID); err != nil {
		return 0, err
	}

	condBytes, err := json.Marshal(in.Conditions)
	if err != nil {
		return 0, err
	}
	cursorBytes, err := json.Marshal(cursors)
	if err != nil {
		return 0, err
	}
	targetBytes, err := json.Marshal(in.Target)
	if err != nil {
		return 0, err
	}
	var gateStr string
	if in.Gate != nil {
		gb, gErr := json.Marshal(in.Gate)
		if gErr != nil {
			return 0, gErr
		}
		gateStr = string(gb)
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	nextRev, nextState := curRev+1, curState
	if curState == string(StateDisabled) {
		nextState, ownerID = string(StateEnabled), actorPersonID
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
		SET owner_person_id = ?, authority_json = ?, conditions_json = ?, cursors_json = ?, state = ?,
		    state_reason = CASE WHEN ? = 'enabled' THEN NULL ELSE state_reason END,
		    revision = ?, updated_at = ?
		WHERE watch_id = ?`,
		ownerID, string(authBytes), string(condBytes), string(cursorBytes), nextState, nextState, nextRev, nowStr, replacesID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE standing_watch_settings
		SET name = ?, name_folded = ?, prompt = ?, gate_json = NULLIF(?, ''), gate_baseline_json = NULLIF(?, ''),
		    min_gap_minutes = ?, target_json = ?, workflow_id = ?, model_id = ?,
		    run_spend_limit_usd = ?, allow_unpriced = ?, daily_run_cap = ?, time_zone = ?, interval_anchor = ?
		WHERE watch_id = ?`,
		in.Name, foldStandingName(in.Name), in.Prompt, gateStr, gateBaselineJSON,
		in.MinGapMinutes, string(targetBytes), in.WorkflowID, in.ModelID,
		in.RunSpendLimitUSD, boolToInt(in.AllowUnpriced), in.DailyRunCap, in.TimeZone, nowStr, replacesID); err != nil {
		return 0, db.UniqueConflict(err)
	}
	return nextRev, nil
}
