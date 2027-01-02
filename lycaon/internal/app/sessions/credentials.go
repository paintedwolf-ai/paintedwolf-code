package sessions

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/secretmint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type credentialFiles struct {
	index    *credentialIndex
	harvest  *secretharvest.Runtime
	fp       *secretmatch.Fingerprinter
	queries  *db.Queries
	managed  func(projectID string) []secretmatch.Remembered
	exposure func(ctx context.Context, sessionID, path string) error
}

// newCredentialFiles asks capabilities for the stored secrets at each use,
// because startup builds that service later.
func newCredentialFiles(harvest *secretharvest.Runtime, fp *secretmatch.Fingerprinter, database *db.Store, capabilities func() *secretcap.Service, evidence store.EvidenceRepository, events activityPublisher) *credentialFiles {
	files := &credentialFiles{
		harvest: harvest, fp: fp, queries: db.New(database),
		managed: func(projectID string) []secretmatch.Remembered {
			if capabilities == nil {
				return nil
			}
			service := capabilities()
			if service == nil {
				return nil
			}
			return service.DurableScreeningValues(projectID)
		},
		exposure: evidence.MarkSecretExposureOnRead,
	}
	files.index = newCredentialIndex(files, events)
	return files
}

func (c *credentialFiles) Delivered(ctx context.Context, read tools.CredentialFileRead) error {
	if c == nil || c.exposure == nil {
		return errors.New("secret exposure recorder unavailable")
	}
	if err := c.exposure(ctx, read.SessionID, read.Container); err != nil {
		return err
	}
	if c.harvest == nil || c.fp == nil {
		return nil
	}
	var authored []string
	if read.ProjectID != "" && read.RootID != "" && read.Path != "" {
		var err error
		authored, err = c.queries.ListCredentialAuthoredValues(ctx, db.ListCredentialAuthoredValuesParams{
			ProjectID: read.ProjectID, RootID: read.RootID, Path: read.Path,
		})
		if err != nil {
			slog.WarnContext(ctx, "credential authorship unavailable",
				"component", "secret_harvest", "error", err)
		}
	}
	c.harvest.Harvest(secretharvest.ContainerRead{
		RootSessionID: read.RootSessionID, ProjectID: read.ProjectID,
		Container: read.Container, Content: []byte(read.Content),
		Held: c.accountedFor(read.ProjectID, authored),
	})
	return nil
}

func (c *credentialFiles) Authored(ctx context.Context, written tools.AuthoredCredentialValues) error {
	if c == nil || c.fp == nil || c.queries == nil {
		return nil
	}
	managed := c.managedFingerprints(written.ProjectID)
	now := timelayout.Format(time.Now())
	for _, value := range written.Values {
		fp := c.fp.Fingerprint(value)
		if managed[fp] || c.harvest.Has(written.RootSessionID, fp) || c.harvest.HasFileValue(written.ProjectID, fp) {
			continue
		}
		if err := c.queries.InsertCredentialAuthoredValue(ctx, db.InsertCredentialAuthoredValueParams{
			ProjectID: written.ProjectID, RootID: written.RootID, Path: written.Path,
			ValueFingerprint: string(fp), SessionID: written.SessionID,
			ToolCallID: written.ToolCallID, CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// accountedFor reports a file value that needs no evidence of its own: the
// model wrote it there, or it is or contains a managed value.
func (c *credentialFiles) accountedFor(projectID string, authored []string) func(value string) bool {
	var managed []secretmatch.Remembered
	if c.managed != nil && projectID != "" {
		managed = c.managed(projectID)
	}
	held := make(map[secretmatch.SecretFingerprint]bool, len(managed)+len(authored))
	for _, value := range managed {
		held[c.fp.Fingerprint(value.Secret)] = true
	}
	for _, fp := range authored {
		held[secretmatch.SecretFingerprint(fp)] = true
	}
	return func(value string) bool {
		return held[c.fp.Fingerprint(value)] || secretmatch.ScreenedWithin(value, managed)
	}
}

func (c *credentialFiles) managedFingerprints(projectID string) map[secretmatch.SecretFingerprint]bool {
	held := map[secretmatch.SecretFingerprint]bool{}
	if c.managed == nil || projectID == "" {
		return held
	}
	for _, value := range c.managed(projectID) {
		held[c.fp.Fingerprint(value.Secret)] = true
	}
	return held
}

func wireCredentialObservations(mgr *session.Host, fp *secretmatch.Fingerprinter, matcher *secretmatch.Matcher, harvest *secretharvest.Runtime) {
	if mgr == nil {
		return
	}
	mgr.ToolPolicy.SetCredentialSlotProvider(func(ctx context.Context, sess *api.Session) *secretmint.Inspector {
		if view := mgr.Catalog.ViewForSession(ctx, sess); view != nil {
			return view.CredentialSlots
		}
		return nil
	})
	mgr.ToolPolicy.SetSecretFingerprinter(fp)
	mgr.ToolPolicy.SetIgnoredCredentialCandidate(func(ctx context.Context, projectID, value string) bool {
		return matcher.Ignored(secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{ProjectID: projectID}), value)
	})
	if harvest != nil {
		mgr.ToolPolicy.SetHarvestedFingerprint(func(root string, f secretmatch.SecretFingerprint) bool {
			return harvest.Has(root, f)
		})
	}
}
