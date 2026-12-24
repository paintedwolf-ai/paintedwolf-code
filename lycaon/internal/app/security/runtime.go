package security

import (
	"context"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/presence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectignore"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretspan"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workscope"
)

type Runtime struct {
	Authority              *authzcontext.Capturer
	spawnAgents            func(context.Context, string) []string
	Sockets                *approvalstate.SocketCapabilityRuntime
	DirectIP               *approvalstate.DirectIPCapabilityRuntime
	Detections             *Detections
	Presence               *presence.Broker
	Unlocks                *presence.Unlocks
	Spans                  *secretspan.Screener
	publishVault           func(string, *presence.Unlocks)
	ctx                    context.Context
	database               *db.Store
	sessions               store.SessionRepository
	projects               *project.SQLRegistry
	trust                  atomic.Pointer[settings.TrustSurfacesStore]
	remember               func(secretmatch.RememberFunc)
	transcript             atomic.Pointer[transcript.Service]
	sweeps                 workscope.Group
	Matcher                *secretmatch.Matcher
	Ignores                *projectignore.SecretService
	Harvest                *secretharvest.Runtime
	CredentialFiles        tools.CredentialFiles
	capabilities           atomic.Pointer[secretcap.Service]
	Fingerprinter          *secretmatch.Fingerprinter
	releaseCaptureRedactor func()
	releaseMessageRedactor func()
}

func New(ctx context.Context, database *db.Store, sessions *store.Repositories, projects *project.SQLRegistry, trust *settings.TrustSurfacesStore) *Runtime {
	var queries store.SessionRepository
	if sessions != nil {
		queries = sessions.Sessions
	}
	b := &Runtime{ctx: ctx, database: database, sessions: queries, projects: projects, Detections: &Detections{}}
	b.BindTrust(trust)
	return b
}
func (b *Runtime) BindRemember(set func(secretmatch.RememberFunc)) {
	b.remember = set
	if set != nil && b.Harvest != nil {
		harvest := b.Harvest
		set(func(root string, values []secretmatch.Remembered) { harvest.Remember(root, values...) })
	}
}
func secretScreenProject(ctx context.Context) string {
	if projectID := secretmatch.AskAttributionFrom(ctx).ProjectID; projectID != "" {
		return projectID
	}
	return curationctx.SessionFrom(ctx).ProjectID
}

func (b *Runtime) BindTrust(trust *settings.TrustSurfacesStore) { b.trust.Store(trust) }

// CloseSweeps refuses new transcript sweeps and lets running ones finish, since they remove
// secrets from stored rows. When ctx ends first it cancels them.
func (b *Runtime) CloseSweeps(ctx context.Context) error {
	b.sweeps.Seal()
	err := b.sweeps.Wait(ctx)
	if err != nil {
		b.sweeps.Stop()
	}
	return err
}

// ReleaseRedactors detaches this runtime’s process screening callbacks.
func (b *Runtime) ReleaseRedactors() {
	if b.releaseCaptureRedactor != nil {
		b.releaseCaptureRedactor()
		b.releaseCaptureRedactor = nil
	}
	if b.releaseMessageRedactor != nil {
		b.releaseMessageRedactor()
		b.releaseMessageRedactor = nil
	}
}
