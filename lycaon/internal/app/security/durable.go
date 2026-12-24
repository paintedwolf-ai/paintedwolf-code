package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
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
	capabilities := b.Capabilities()
	if capabilities != nil {
		service.SetSweepEvidence(capabilities.ScreeningValues)
	}
	b.transcript.Store(service)
	if capabilities != nil {
		capabilities.AddScreeningInvalidationObserver(func(_ context.Context, projectID string) {
			// Scheduling runs after writer release and completes within the request drain.
			b.sweepManagedSecretTrees(b.ctx, projectID) //nolint:contextcheck // Committed protection survives request cancellation.
		})
		b.sweepManagedSecretTrees(b.ctx, "")
	}
	return nil
}

func (b *Runtime) sweepManagedSecretTrees(ctx context.Context, projectID string) {
	rows, err := db.New(b.database).ListSessions(ctx)
	if err != nil {
		slog.WarnContext(ctx, "could not refresh managed secret transcript screening", "error", err)
		return
	}
	var owed []string
	if service := b.transcript.Load(); service != nil && projectID == "" {
		if owed, err = service.OwedSweeps(ctx); err != nil {
			slog.WarnContext(ctx, "could not read owed secret sweeps", "error", err)
		}
	}
	for _, row := range rows {
		if row.ParentSessionID.Valid || (projectID != "" && row.ProjectID != projectID) {
			continue
		}
		if slices.Contains(owed, row.ID) || len(b.Capabilities().DurableScreeningValues(row.ProjectID)) > 0 {
			b.Harvest.Invalidate(row.ID)
		}
	}
}

func storedTextRedactor(matcher *secretmatch.Matcher) sessionstore.TextRedactor {
	return func(ctx context.Context) func(string) string { return llm.StorageTextRedactor(ctx, matcher) }
}

// storedTextScreening screens stored copies with the evidence of their session
// and names that evidence, so a later pass can tell what was already done.
func (b *Runtime) storedTextScreening(matcher *secretmatch.Matcher) storedtext.Screener {
	return func(ctx context.Context, projectID, sessionID string) storedtext.Screening {
		attribution := secretmatch.AskAttributionFrom(ctx)
		attribution.ProjectID, attribution.SessionID = projectID, sessionID
		ctx = secretmatch.WithAskAttribution(ctx, attribution)
		// Named before use: a value learned in between is only screened early.
		lasting, passing := b.namedEvidence(ctx, matcher, projectID)
		return storedtext.Screening{
			Redact: llm.StorageTextRedactor(ctx, matcher), Blank: llm.StorageTextBlanker(ctx, matcher),
			Lasting: lasting, Passing: passing,
		}
	}
}

// namedEvidence digests the evidence that a restart restores apart from the
// values only this process has seen. Text stored while a value was forgotten
// was not screened against it.
func (b *Runtime) namedEvidence(ctx context.Context, matcher *secretmatch.Matcher, projectID string) (lasting, passing string) {
	kept := map[secretmatch.SecretFingerprint]bool{}
	if capabilities := b.Capabilities(); capabilities != nil {
		for _, value := range capabilities.DurableScreeningValues(projectID) {
			kept[b.Fingerprinter.Fingerprint(value.Secret)] = true
		}
	}
	for _, value := range b.Harvest.FileValues(projectID) {
		kept[value.Fingerprint] = true
	}
	known, ignored := matcher.Evidence(ctx)
	rules := matcher.CatalogVersion()
	all := sha256.New()
	_, _ = fmt.Fprintln(all, rules, ignored)
	seen := 0
	for _, fingerprint := range known {
		if kept[fingerprint] {
			_, _ = fmt.Fprintln(all, fingerprint)
			continue
		}
		seen++
	}
	lasting = hex.EncodeToString(all.Sum(nil))
	if seen == 0 {
		return lasting, ""
	}
	_, _ = fmt.Fprintln(all, known)
	return lasting, hex.EncodeToString(all.Sum(nil))
}
