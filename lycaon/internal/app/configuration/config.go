package configuration

import (
	"context"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sshproxy"
	"github.com/lycaon/lycaon/internal/startupprotocol"
	"github.com/lycaon/lycaon/internal/webresearch"
)

// Config holds serve-time options for app.Build.
type Config struct {
	ConfigRoot  string
	DBPath      string
	ListenAddr  string
	MockLLMPath string
	// Startup reports bundled-engine boot progress to the desktop parent.
	Startup startupprotocol.Sink
	// WebResearchExchange supplies bounded research exchanges; nil uses the host transport.
	WebResearchExchange webresearch.Exchange
	// APIToken is the bearer the desktop delivered over the private startup
	// pipe; empty resolves it from the environment or generates one.
	APIToken string
	// TestUtilityCalls, when set, pins whether utility calls may dispatch
	// instead of the environment deciding.
	TestUtilityCalls llm.UtilityCallsPolicy
	// TestLLMClient, when set, is used as the session LLM client instead of the bundled mock.
	TestLLMClient modelcall.LLMClient
	// TestDecider, when set, answers turn decisions instead of the engine the
	// environment resolves.
	TestDecider decide.Decider
	// TestMCPConnector, when set, avoids spawning real MCP subprocesses during app.Build.
	TestMCPConnector mcp.SessionConnector
	// TestMCPGlobalOverridePath isolates MCP enablement from the developer machine config.
	TestMCPGlobalOverridePath string
	// TestScanRegistry, when set, replaces bundled scanners for deterministic scan tests.
	TestScanRegistry scan.CodeScannerRegistry
	// TestAdvisoryDatabase, when set, is the OSV export bundled dependency
	// scanners match against without contacting the advisory endpoint.
	TestAdvisoryDatabase string
	// TestModelFeedDocument, when set, is the models.dev document the shared
	// model feed serves without contacting models.dev.
	TestModelFeedDocument string
	// TestCostPricer, when set, replaces NoopPricer in tests.
	TestCostPricer cost.Pricer
	// TestSessionLimits supplies session limits in tests.
	TestSessionLimits *settings.SessionLimits
	// TestChangeDebounce overrides the process coalesce window for an isolated host.
	TestChangeDebounce time.Duration
	// TestFileOperationHold runs before each file operation's work, while it
	// is still cancelable.
	TestFileOperationHold func(context.Context, fileops.Request)
	// TestRecoveryResult replaces what each startup recovery returned.
	TestRecoveryResult func(entry string, err error) error
	// TestReleaseHold runs before each resource's cleanup when the engine
	// closes; its error stands for a cleanup that did not end.
	TestReleaseHold func(name string) error
	// TestProgramClock overrides the clock used for program inline wait budgets.
	TestProgramClock commandprogram.Clock
	// TestPresenceClock overrides the clock editor presence expires on.
	TestPresenceClock commandprogram.Clock
	// TestStoreCommitObserver sees each store write transaction as it commits.
	TestStoreCommitObserver db.CommitObserver
	// TestSecretMatcher supplies outbound secret matching in tests.
	TestSecretMatcher *secretmatch.Matcher
	// TestOrchestrator, when set, builds the workflow orchestrator from the
	// production dependencies so tests can substitute leg dispatch.
	TestOrchestrator func(orchestration.OrchestratorDeps) orchestration.Orchestrator
	// TestGitStartSSH overrides the managed Git SSH transport service factory.
	TestGitStartSSH func(context.Context, sshproxy.DialFunc) (*gitexec.AgentSSH, error)
}

func (c Config) ResolveListenAddr() (string, error) {
	if c.ListenAddr != "" {
		return c.ListenAddr, nil
	}
	addr, err := api.ResolveListenAddr()
	if err != nil {
		return "", fmt.Errorf("listen address: %w", err)
	}
	return addr, nil
}

func (c Config) ResolveDBPath() (string, error) {
	if c.DBPath != "" {
		return c.DBPath, nil
	}
	path, err := db.DefaultPath()
	if err != nil {
		return "", fmt.Errorf("database path: %w", err)
	}
	return path, nil
}
