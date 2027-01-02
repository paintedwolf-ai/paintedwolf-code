package interactions

// Production sources that hold a reader fact to one value class on a
// recipient. A recorded fact observed with two classes fails as stale.
const (
	srcCommandSticky        = "config/packs/painted-wolf/*/tools/profiles: command is sticky in every shipped profile, so it is never loadable"
	srcTerminalOpenSticky   = "config/packs/painted-wolf/platform/host/coordinator-surfaces.yaml lists terminal_open only on floors, never as loadable"
	srcCoordinatorRole      = "internal/prompts/reader_facts.go:buildReaderFacts sets isCoordinator from the coordinator profile or a surface"
	srcWorkerRole           = "internal/prompts/reader_facts.go:buildReaderFacts: a worker profile has no surface, so isCoordinator is false"
	srcCoordinatorOnlyFacts = "internal/prompts/reader_facts.go:fillCoordinatorReaderFacts runs for the coordinator only"
	srcSpawnRoster          = "internal/session/readerfacts/resolver.go:Derive gives worker children no spawn roster"
	srcBranchView           = "internal/session/workerworkspace:OnWorkerBranch holds for worker children only"
	srcSessionParent        = "internal/session/readerfacts/resolver.go:Derive sets WorkerLeg from the session's parent, which every worker has and a coordinator has not"
	srcRunnerTimings        = "internal/toolcontract:ProgramInlineWait and ProgramParkThreshold"
	srcPlanFields           = "internal/conditions:PlanStubHeadings and PlanBlueprintField over the bundled plan fields"
	srcStartLimits          = "internal/prompts/worker_start_limits.go reads them from the schema of a worker's start"
	srcFindingLimits        = "internal/findings:SummaryMaxChars and BodyMaxBytes"
	srcCadence              = "internal/prompts/reader_facts.go:fillCoordinatorReaderFacts sets visual_review_cadence on_request"
	srcWorkerReadScope      = "config/packs/painted-wolf/*/tools/profiles: no worker profile sets read_scope"
)

var readerFactConstraints = map[string]map[string]string{
	RecipientCoordinator: {
		"can_request_command_verify":         srcCommandSticky,
		"can_request_git_bisect":             srcCommandSticky,
		"can_request_git_commit":             srcCommandSticky,
		"can_request_git_read":               srcCommandSticky,
		"is_coordinator":                     srcCoordinatorRole,
		"on_worker_branch":                   srcBranchView,
		"plan_research_depths":               srcPlanFields,
		"plan_stub_headings":                 srcPlanFields,
		"runner_inline_wait_seconds":         srcRunnerTimings,
		"runner_park_seconds":                srcRunnerTimings,
		"finding_summary_characters":         srcFindingLimits,
		"finding_body_bytes":                 srcFindingLimits,
		"tool_profile":                       srcCoordinatorRole,
		"visual_review_cadence":              srcCadence,
		"visual_show_terminal_needs_request": srcTerminalOpenSticky,
		"worker_start_limits":                srcStartLimits,
		"worker_leg":                         srcSessionParent,
	},
	RecipientWorker: {
		"can_spawn_implementer":      srcSpawnRoster,
		"can_spawn_workers":          srcSpawnRoster,
		"card_may_dispatch":          srcCoordinatorOnlyFacts,
		"step_writes":                srcCoordinatorOnlyFacts,
		"execution_mode":             srcCoordinatorOnlyFacts,
		"is_coordinator":             srcWorkerRole,
		"plan_research_depths":       srcPlanFields,
		"plan_stub_headings":         srcPlanFields,
		"read_globs":                 srcCoordinatorOnlyFacts,
		"read_scope_set":             srcWorkerReadScope,
		"runner_inline_wait_seconds": srcRunnerTimings,
		"runner_park_seconds":        srcRunnerTimings,
		"finding_summary_characters": srcFindingLimits,
		"finding_body_bytes":         srcFindingLimits,
		"surface_card_label":         srcCoordinatorOnlyFacts,
		"surface_card_rule":          srcCoordinatorOnlyFacts,
		"surface_id":                 srcCoordinatorOnlyFacts,
		"surface_publishes_text":     srcCoordinatorOnlyFacts,
		"visual_review_cadence":      srcCoordinatorOnlyFacts,
		"worker_start_limits":        srcStartLimits,
		"worker_leg":                 srcSessionParent,
	},
}
