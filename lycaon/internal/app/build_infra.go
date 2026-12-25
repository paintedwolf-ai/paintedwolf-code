package app

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/api/capabilityadmin"
	"github.com/lycaon/lycaon/internal/app/deviceidentity"
	"github.com/lycaon/lycaon/internal/app/eventing"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"os"
)

func (b *serveBuilder) wireToolRuntime() error {
	if err := b.decisions.Load(b.startup.cfg.TestDecider, b.localModels.Decision); err != nil {
		return err
	}
	b.startup.resources.Track("decision-engine", 47, b.decisions.Close)
	privateGit, err := workspace.OpenPrivateGit(enginepaths.WorkerBranchesRootUnder(b.storage.Directory))
	if err != nil {
		return err
	}
	matcher, err := b.security.LoadMatcher(b.startup.ctx, b.startup.cfg.TestSecretMatcher)
	if err != nil {
		return err
	}
	b.execution, err = execution.Build(b.settings.Service, b.catalog.ModuleRoot, b.catalog.Effective, b.decisions.Rerank, privateGit, gitCommitRecords(b.storage.Directory), matcher)
	if err != nil {
		return err
	}
	if pySvc := b.execution.Host.Commands.PortablePython(); pySvc != nil {
		pySvc.SetReceiptStore(pythonevidence.NewSQLReceiptStore(b.storage.Database))
	}

	b.startup.resources.Track("egress-approvals", 56, b.execution.Host.Authority.ReleaseEgressApprovals)
	b.startup.resources.Track("egress-policy", 160, func(context.Context) error { b.execution.Host.Authority.ReleaseEgressPolicy(); return nil })
	b.providers.BindCurator()
	detectionSettings := b.settings.ProjectSurfaceGate(projectcontrib.SurfaceScanConfig, b.storage.Projects)
	hostContext := b.startup.ctx
	b.security.Detections.Load(b.storage.Directory, b.settings.Service.Protections, b.catalog.DeviceView.DetectionPacks(),
		func(projectID string) (string, error) { return detectionSettings.PrimaryDir(hostContext, projectID) }, b.execution.Host.Authority)
	return b.execution.LoadGuidance()
}

func (b *serveBuilder) wireEvents() error {
	b.settings.BuildHostPower(b.startup.resources)
	eventRuntime, err := eventing.Build(b.startup.ctx, b.storage.Database, b.storage.Sessions, b.storage.Projects, b.settings.Power, b.sessions.Manager.Runner.SubmissionState, b.sessions.Manager.Runner.SubmissionState, b.sessions.Manager.Chats, b.startup.resources, b.sessions.Manager.ContextPreparation)
	if err != nil {
		return err
	}
	b.events = eventRuntime
	b.sessions.Manager.ToolPolicy.Pipeline.SetEventPublisher(oarHostEventPublisher{publisher: eventRuntime.Publisher})
	b.sessions.Manager.SetAgentPresence(eventRuntime.Agents)
	publisher, vaultContext := eventRuntime.Publisher, b.startup.ctx
	b.security.BindVaultPublisher(func(chat string, unlocks *presence.Unlocks) {
		publisher.PublishChatVault(vaultContext, capabilityadmin.ChatVaultState(chat, unlocks))
	})
	if err := b.registerRecovery(bootrecovery.Entry{
		Name: "rewind-operations", Kind: bootrecovery.KindJournal, Phase: bootrecovery.PhaseBuild,
		After: []string{"tool-invocations", "source-mutations", "editor-documents"},
		Run:   b.sessions.Manager.Chats.Rewinds.RecoverRewinds,
	}); err != nil {
		return err
	}
	if err := b.wireCheckpointRuntime(); err != nil {
		return err
	}

	b.identity, err = deviceidentity.Load(b.startup.ctx, b.startup.cfg.APIToken)
	if err != nil {
		return err
	}

	logFields := []any{"level", os.Getenv("LYCAON_LOG_LEVEL")}
	if path := observability.ActiveLogFilePath(); path != "" {
		logFields = append(logFields, "file", path)
	}
	b.startup.logger.Info("logging configured", logFields...)
	b.worker.cfg, err = worker.LoadWorkersConfig()
	if err != nil {
		return fmt.Errorf("workers config: %w", err)
	}
	return nil
}

func (b *serveBuilder) loadConfig() error {
	if _, err := tsparse.LoadConfig(); err != nil {
		return fmt.Errorf("source parsing: %w", err)
	}
	if err := b.settings.Load(b.startup.cfg, b.startup.resources); err != nil {
		return err
	}
	b.security.BindTrust(b.settings.Service.TrustSurfaces)
	if err := b.catalog.Load(b.startup.ctx, b.startup.logger); err != nil {
		return err
	}
	// Each compiled view holds megabytes; a closed host keeps none.
	b.startup.resources.Track("catalog-views", 160, func(context.Context) error { b.catalog.ViewCache.Clear(); return nil })
	return nil
}
