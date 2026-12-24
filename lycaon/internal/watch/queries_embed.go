package watch

import _ "embed"

//go:embed active_run_for_watch.sql
var activeRunForWatchSQL string

//go:embed cancel_not_started_runs.sql
var cancelNotStartedRunsSQL string

//go:embed count_pending_matches.sql
var countPendingMatchesSQL string

//go:embed count_sampled_alternatives.sql
var countSampledAlternativesSQL string

//go:embed dispatchable_runs.sql
var dispatchableRunsSQL string

//go:embed pending_change_run.sql
var pendingChangeRunSQL string

//go:embed rebind_manual_runs_on_resume.sql
var rebindManualRunsOnResumeSQL string

//go:embed reconcile_reserved_request_attempt.sql
var reconcileReservedRequestAttemptSQL string

//go:embed reconcile_reserved_request_worker.sql
var reconcileReservedRequestWorkerSQL string

//go:embed reconcile_standing_executions.sql
var reconcileStandingExecutionsSQL string

//go:embed recover_wake_retries.sql
var recoverWakeRetriesSQL string

//go:embed release_terminal_initial_watch_slot.sql
var releaseTerminalInitialWatchSlotSQL string

//go:embed reservable_standing_run.sql
var reservableStandingRunSQL string

//go:embed settle_standing_run.sql
var settleStandingRunSQL string

//go:embed standing_open_revision.sql
var standingOpenRevisionSQL string

//go:embed standing_run_occupied.sql
var standingRunOccupiedSQL string

//go:embed suspend_standing_watch.sql
var suspendStandingWatchSQL string

//go:embed wake_worker_retry_demand.sql
var wakeWorkerRetryDemandSQL string

//go:embed projects_with_waiting_runs.sql
var projectsWithWaitingRunsSQL string

//go:embed sessions_with_open_runs.sql
var sessionsWithOpenRunsSQL string
