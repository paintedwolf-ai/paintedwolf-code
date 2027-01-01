package wiring

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/webresearch"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

type options struct {
	webResearchExchange     webresearch.Exchange
	llmClient               modelcall.LLMClient
	decider                 decide.Decider
	recording               bool
	recordedScript          *llm.MockConfig
	autoCompleteLegs        bool
	autoFailLegs            bool
	failLegs                bool
	replaceManifests        map[string]workflowdef.Manifest
	useBundledScanners      bool
	scanRegistry            scan.CodeScannerRegistry
	scanner                 scan.CodeScanner
	maxToolResultBytes      int
	coordinatorLoopDisabled bool
	productionCostPricer    bool
	secretMatcher           *secretmatch.Matcher
	mcpConnector            mcp.SessionConnector
	installedPackDirs       []string
	changeDebounce          time.Duration
	fileOperationHold       func(context.Context, fileops.Request)
	programClock            commandprogram.Clock
	presenceClock           commandprogram.Clock
	storeCommitObserver     db.CommitObserver
	globalApprovalPosture   gate.Posture
	configRoot              *string
	modelFeedFixture        bool
	utilityCallsPolicy      llm.UtilityCallsPolicy
	gitStartSSH             func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
}

// A scripted model calls surface tools outright, so the default decider
// loads every unit a turn could carry, the way a trained engine would for the
// request the script models. WithDecider(decide.Absent{}) restores the
// engine-less product default for tests that exercise loading itself.
func defaultOptions() options {
	return options{decider: decidetest.LoadAll{}}
}

// WithDecider injects the decision engine the session manager consults.
func WithDecider(d decide.Decider) Option {
	return func(o *options) {
		o.decider = d
	}
}

// Option configures BuildForTest.
type Option func(*options)

// Packs are installed into the isolated extension cache before app construction.
func WithInstalledPack(dirs ...string) Option {
	return func(o *options) { o.installedPackDirs = append(o.installedPackDirs, dirs...) }
}

// WithRecordingLLM wraps the mock provider in a RecordingClient exposed on
// Harness.Recording. It records each request after the outbound secret screen.
func WithRecordingLLM() Option {
	return func(o *options) {
		o.recording = true
	}
}

// WithRecordedScript records like WithRecordingLLM with script as the model.
func WithRecordedScript(script *llm.MockConfig) Option {
	return func(o *options) {
		o.recording, o.recordedScript = true, script
	}
}

// WithLLMClient injects a custom LLM client via app.Config.TestLLMClient.
func WithLLMClient(client modelcall.LLMClient) Option {
	return func(o *options) {
		o.llmClient = client
	}
}

// WithUtilityCallsPolicy configures the host's provider utility-call dispatch
// policy before boot so startup feed refresh and utility consumers honor it.
func WithUtilityCallsPolicy(policy llm.UtilityCallsPolicy) Option {
	return func(o *options) {
		o.utilityCallsPolicy = policy
	}
}

// WithSecretMatcher injects a test outbound secret matcher.
func WithSecretMatcher(m *secretmatch.Matcher) Option {
	return func(o *options) {
		o.secretMatcher = m
	}
}

// WithFileOperationHold runs hold before each file operation's work, while it
// is still cancelable.
func WithFileOperationHold(hold func(context.Context, fileops.Request)) Option {
	return func(o *options) { o.fileOperationHold = hold }
}

// WithProgramClock overrides the clock used for program inline wait budgets.
func WithProgramClock(clock commandprogram.Clock) Option {
	return func(o *options) { o.programClock = clock }
}

// WithPresenceClock overrides the clock editor presence expires on.
func WithPresenceClock(clock commandprogram.Clock) Option {
	return func(o *options) { o.presenceClock = clock }
}

// WithStoreCommitObserver hands each store write transaction to observe as it
// commits, before the commit is durable.
func WithStoreCommitObserver(observe db.CommitObserver) Option {
	return func(o *options) { o.storeCommitObserver = observe }
}

// WithMCPConnector replaces the default mcptest.Connector used by BuildForTest.
func WithMCPConnector(c mcp.SessionConnector) Option {
	return func(o *options) {
		o.mcpConnector = c
	}
}

// WithProductionCostPricer selects pricing from device settings.
func WithProductionCostPricer() Option {
	return func(o *options) {
		o.productionCostPricer = true
	}
}

// WithModelFeedFixture serves the bundled models.dev fixture as the shared
// model feed, so a feed refresh reads no network.
func WithModelFeedFixture() Option {
	return func(o *options) { o.modelFeedFixture = true }
}

// WithManifestRegistry replaces the bundled workflow manifest registry.
func WithManifestRegistry(manifests map[string]workflowdef.Manifest) Option {
	return func(o *options) {
		o.replaceManifests = manifests
	}
}

// WithAutoCompleteLegs records dispatched leg outcomes automatically.
func WithAutoCompleteLegs() Option {
	return func(o *options) {
		o.autoCompleteLegs = true
	}
}

// WithAutoFailLegs dispatches topology legs and settles each started worker as failed.
func WithAutoFailLegs() Option {
	return func(o *options) {
		o.autoFailLegs = true
	}
}

// WithFailingLegs returns an error while dispatching topology legs through the real orchestrator.
func WithFailingLegs() Option {
	return func(o *options) {
		o.failLegs = true
	}
}

// WithMaxToolResultBytes lowers how long a tool result may be.
func WithMaxToolResultBytes(limit int) Option {
	return func(o *options) { o.maxToolResultBytes = limit }
}

// WithScanner replaces the harness's mock scanner.
func WithScanner(scanner scan.CodeScanner) Option {
	return func(o *options) { o.scanner = scanner }
}

// WithBundledScanners uses the bundled registry in security end-to-end tests.
func WithBundledScanners() Option {
	return func(o *options) {
		o.useBundledScanners = true
	}
}

// WithScanRegistry injects a custom scanner registry for deterministic scan lifecycle tests.
func WithScanRegistry(reg scan.CodeScannerRegistry) Option {
	return func(o *options) {
		o.scanRegistry = reg
	}
}

// Disabling host wakes lets fixtures drive each coordinator turn explicitly.
func WithoutCoordinatorLoop() Option {
	return func(o *options) {
		o.coordinatorLoopDisabled = true
	}
}

// WithChangeDebounce sets the process coalesce window for worktree changes
// while the host runs. A test that waits for every change to be delivered
// settles in about this window instead of the production one.
func WithChangeDebounce(delay time.Duration) Option {
	return func(o *options) {
		o.changeDebounce = delay
	}
}

// withGlobalApprovalPosture sets the global approval posture once the host is built.
func withGlobalApprovalPosture(posture gate.Posture) Option {
	return func(o *options) { o.globalApprovalPosture = posture }
}

// withConfigRoot boots with dir as the configuration root in place of the checkout.
func withConfigRoot(dir string) Option {
	return func(o *options) { o.configRoot = &dir }
}

// WithWebResearchExchange supplies the harness's bounded research exchange.
func WithWebResearchExchange(exchange webresearch.Exchange) Option {
	return func(o *options) { o.webResearchExchange = exchange }
}

// WithGitStartSSH overrides the managed Git SSH transport service factory.
func WithGitStartSSH(fn func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)) Option {
	return func(o *options) { o.gitStartSSH = fn }
}
