package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/secretmatch"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/storedtext"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (b *Runtime) BindTranscript(matcher *secretmatch.Matcher, service *transcript.Service) error {
	// Store and pre-spill projection share the same evidence and field walker.
	redact := func(ctx context.Context, msg wire.Message) (wire.Message, bool) {
		return llm.RedactMessageForStorage(ctx, matcher, msg)
	}
	if b.releaseMessageRedactor != nil {
		b.releaseMessageRedactor()
	}
	b.releaseMessageRedactor = sessionstore.SetMessageRedactor(redact, storedTextRedactor(matcher))
	if service == nil {
		b.transcript.Store(nil)
		return nil
	}
	service.SetRedactor(redact)
	if err := service.SetScreener(b.ctx, b.storedTextScreening(matcher)); err != nil {
		return err
	}
	b.transcript.Store(service)
	b.Harvest.OnFilesChanged(b.sweepProject)
	if capabilities := b.Capabilities(); capabilities != nil {
		service.SetSweepEvidence(capabilities.ScreeningValues)
		// Scheduling runs after writer release and completes within the request drain.
		capabilities.AddScreeningInvalidationObserver(func(_ context.Context, projectID string) {
			b.sweepProject(projectID)
		})
	}
	return nil
}

// ResumeSweeps announces, before text is served, the sweep of every chat that
// was not screened to the end against what is known now.
func (b *Runtime) ResumeSweeps(ctx context.Context) error {
	service := b.transcript.Load()
	if err := service.ReopenFindings(ctx); err != nil {
		return err
	}
	projects, err := db.New(b.database).ListScreenedProjects(ctx)
	if err != nil {
		return err
	}
	for _, projectID := range projects {
		if err := service.AnnounceSweeps(ctx, projectID, b.Harvest.Advance); err != nil {
			return err
		}
	}
	return nil
}

// RunSweeps does the announced sweeps.
func (b *Runtime) RunSweeps(ctx context.Context) error {
	return b.transcript.Load().SweepAnnounced(ctx)
}

// sweepProject sweeps a project's chats after a change to its evidence, which
// outlives the request that made it.
func (b *Runtime) sweepProject(projectID string) {
	service := b.transcript.Load()
	if err := service.AnnounceSweeps(b.ctx, projectID, b.Harvest.Advance); err != nil {
		slog.WarnContext(b.ctx, "could not find the chats to screen again", "error", err)
		return
	}
	go func() { _ = service.SweepAnnounced(b.ctx) }()
}

func storedTextRedactor(matcher *secretmatch.Matcher) sessionstore.TextRedactor {
	return func(ctx context.Context) func(string) string { return llm.StorageTextRedactor(ctx, matcher) }
}

// storedTextScreening screens stored copies with the evidence of their session
// and names that evidence, so a later pass can tell what was already done.
func (b *Runtime) storedTextScreening(matcher *secretmatch.Matcher) storedtext.Screener {
	return storedtext.Screener{
		Evidence: func(ctx context.Context, projectID, rootSessionID string) storedtext.Evidence {
			return b.nameEvidence(ctx, matcher, projectID, rootSessionID)
		},
		Findings: findings{b},
		Redact: func(ctx context.Context, projectID, sessionID string) func(string) string {
			return llm.StorageTextRedactor(attributed(ctx, projectID, sessionID), matcher)
		},
		Blank: func(ctx context.Context, projectID, sessionID string) func(string) string {
			return llm.StorageTextBlanker(attributed(ctx, projectID, sessionID), matcher)
		},
	}
}

func attributed(ctx context.Context, projectID, sessionID string) context.Context {
	attribution := secretmatch.AskAttributionFrom(ctx)
	attribution.ProjectID, attribution.SessionID = projectID, sessionID
	return secretmatch.WithAskAttribution(ctx, attribution)
}

// nameEvidence digests device-keyed fingerprints, so that no value can be
// guessed from the name. What only this process has found is named apart: after
// a restart it would make every chat look unscreened.
func (b *Runtime) nameEvidence(ctx context.Context, matcher *secretmatch.Matcher, projectID, rootSessionID string) storedtext.Evidence {
	ignored := maps.Keys(matcher.ClassificationSnapshot(attributed(ctx, projectID, "")))
	restored := maps.Keys(b.restoredValues(projectID))
	return storedtext.Evidence{
		Lasting: nameOf(matcher.CatalogVersion(), slices.Sorted(ignored), slices.Sorted(restored)),
		Found:   nameFound(b.foundValues(projectID, rootSessionID)),
	}
}

func nameOf(parts ...any) string {
	digest := sha256.New()
	_, _ = fmt.Fprintf(digest, "%q", parts)
	return hex.EncodeToString(digest.Sum(nil))
}

// restoredValues are the values that a restart brings back by itself.
func (b *Runtime) restoredValues(projectID string) map[secretmatch.SecretFingerprint]bool {
	restored := map[secretmatch.SecretFingerprint]bool{}
	if capabilities := b.Capabilities(); capabilities != nil {
		for _, value := range capabilities.DurableScreeningValues(projectID) {
			restored[b.Fingerprinter.Fingerprint(value.Secret)] = true
		}
	}
	for _, value := range b.Harvest.FileValues(projectID) {
		restored[value.Fingerprint] = true
	}
	return restored
}
