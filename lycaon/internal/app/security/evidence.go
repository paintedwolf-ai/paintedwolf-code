package security

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectignore"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tools"
)

func (b *Runtime) LoadMatcher(ctx context.Context, override *secretmatch.Matcher) (*secretmatch.Matcher, error) {
	if b.Matcher != nil {
		return b.Matcher, nil
	}
	if override != nil {
		b.Matcher = override
		fingerprinter, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x5a}, 32))
		if err != nil {
			return nil, fmt.Errorf("test secret fingerprint key: %w", err)
		}
		b.Matcher.SetFingerprinter(fingerprinter)
		b.InstallEvidence(ctx, b.Matcher, fingerprinter)
		return b.Matcher, nil
	}
	m, err := secretmatch.BuildMatcher()
	if err != nil {
		return nil, fmt.Errorf("secret patterns: %w", err)
	}
	fingerprinter, err := secretmatch.OpenFingerprinter()
	if err != nil {
		return nil, fmt.Errorf("secret fingerprint key: %w", err)
	}
	m.SetFingerprinter(fingerprinter)
	b.InstallEvidence(ctx, m, fingerprinter)
	b.Matcher = m
	return m, nil
}

// InstallEvidence binds matcher evidence to the managed secret stores.
func (b *Runtime) InstallEvidence(ctx context.Context, m *secretmatch.Matcher, fp *secretmatch.Fingerprinter) {
	b.Matcher, b.Fingerprinter = m, fp
	b.Harvest = secretharvest.NewRuntime(fp)
	harvest := b.Harvest
	harvest.SetProjectResolver(func(rootSessionID string) string {
		if b.sessions == nil {
			return ""
		}
		sess, err := b.sessions.Get(context.WithoutCancel(ctx), rootSessionID)
		if err != nil || sess == nil {
			return ""
		}
		return sess.ProjectID
	})
	m.SetHarvestSource(func(ctx context.Context) []secretmatch.HarvestedValue {
		var values []secretharvest.Value
		attribution := secretmatch.AskAttributionFrom(ctx)
		harvest.BindSessionProject(attribution.RootSessionID, secretScreenProject(ctx))
		switch {
		case attribution.RootSessionID != "":
			values = harvest.ValuesFor(attribution.RootSessionID)
			if project := secretScreenProject(ctx); project != "" {
				values = append(values, harvest.FileValues(project)...)
			} else {
				values = append(values, harvest.FileValuesForSession(attribution.RootSessionID)...)
			}
		case attribution.ProjectID != "":
			values = harvest.ValuesForProject(attribution.ProjectID)
		default:
			values = harvest.AllValues()
		}
		var managed []secretmatch.Remembered
		if service := b.Capabilities(); service != nil {
			managed = service.DurableScreeningValues(secretScreenProject(ctx))
		}
		protected := make(map[string]bool, len(managed))
		out := make([]secretmatch.HarvestedValue, 0, len(values)+len(managed))
		for _, v := range managed {
			protected[v.Secret] = true
			out = append(out, secretmatch.HarvestedValue{
				Name: v.Name, Container: v.Origin, Secret: v.Secret,
				Fingerprint: fp.Fingerprint(v.Secret), RuleID: v.RuleID,
				Title: v.Title, Source: v.Source, Retired: v.Retired, NonDisclosable: true,
			})
		}
		for _, v := range values {
			// Retained protection takes precedence over remembered capability
			// references and over any weaker evidence for the same bytes.
			if protected[v.Secret()] && (secretmatch.IsManagedRule(v.RuleID) || !v.NonDisclosable) {
				continue
			}
			out = append(out, secretmatch.HarvestedValue{
				Name: v.Name, Container: v.Container,
				Secret: v.Secret(), Fingerprint: v.Fingerprint,
				RuleID: v.RuleID, Title: v.Title, Source: v.Source, Reference: v.Reference,
				Retired: v.Retired, NonDisclosable: v.NonDisclosable,
			})
		}
		return out
	})
	ignores := &projectignore.SecretService{
		Trusted: func(ctx context.Context, projectID string) bool {
			trust := b.trust.Load()
			if b.projects == nil || trust == nil {
				return false
			}
			p, err := b.projects.Get(ctx, projectID)
			return err == nil && trust.Applies(protectedpath.SurfaceScanConfig, *p)
		},
		Roots: func(ctx context.Context, projectID string) ([]projectignore.Root, error) {
			if b.projects == nil {
				return nil, projectignore.ErrUnavailable
			}
			p, err := b.projects.Get(ctx, projectID)
			if err != nil {
				return nil, err
			}
			admitted := project.ObservationRoots(p)
			roots := make([]projectignore.Root, 0, len(admitted))
			for _, r := range admitted {
				roots = append(roots, projectignore.Root{ID: r.ID, Path: r.Path})
			}
			return roots, nil
		},
		Protected: func(ctx context.Context, projectID, value string) bool {
			attr := secretmatch.AskAttributionFrom(ctx)
			attr.ProjectID = projectID
			return m.Protected(secretmatch.WithAskAttribution(ctx, attr), value)
		},
	}
	b.Ignores = ignores
	m.SetIgnoredSource(func(ctx context.Context) map[secretmatch.SecretFingerprint]bool {
		out := map[secretmatch.SecretFingerprint]bool{}
		for _, entry := range ignores.ActiveValues(ctx, secretScreenProject(ctx)) {
			out[fp.Fingerprint(entry.Value)] = true
		}
		return out
	})
	remember := func(rootSessionID string, values []secretmatch.Remembered) {
		harvest.Remember(rootSessionID, values...)
	}
	m.SetRemember(remember)
	if b.remember != nil {
		b.remember(remember)
	}
	// New evidence invalidates earlier screens.
	harvest.OnGrowth(func(growth secretharvest.Growth) {
		if service := b.transcript.Load(); service != nil {
			work, finish, err := b.sweeps.begin(context.WithoutCancel(ctx), growth)
			if err != nil {
				if !growth.Durable {
					slog.WarnContext(ctx, "a secret was learned after transcript sweeps had closed; stored rows may keep it",
						"root_session_id", observability.ShortSessionID(growth.RootSessionID))
				}
				return
			}
			go func() {
				defer finish()
				service.SweepSessionTree(work, growth.RootSessionID, growth.Generation)
			}()
		}
	})
	// Capture tags correlate redacted occurrences.
	if b.releaseCaptureRedactor != nil {
		b.releaseCaptureRedactor()
	}
	b.releaseCaptureRedactor = observability.SetCaptureRedactor(func(text string) string {
		redacted, spans := m.RedactLabeledSpansWhere(context.WithoutCancel(ctx), "", text, nil)
		return secretmatch.ApplyPseudonyms(redacted, spans)
	})
}

// ModelScreeningValuesForWait refreshes the evidence for a provider request with its optional wait observer.
func (b *Runtime) ModelScreeningValuesForWait(ctx context.Context, wait tools.CredentialWait) (values []secretmatch.Remembered, retErr error) {
	ctx, span := observability.BeginBlockingPhase(ctx, observability.PhaseEvidenceWait, observability.PhaseOwner{}, nil, "project_id", wait.ProjectID)
	defer func() { span.End(retErr) }()
	if b.CredentialFiles != nil {
		// The index classifies its own failures as coverage issues; any other
		// error is an internal fault the screen reports without a retry.
		if err := b.CredentialFiles.Await(ctx, wait); err != nil {
			return nil, err
		}
	}
	service := b.Capabilities()
	if service == nil {
		return nil, nil
	}
	return service.ScreeningValues(ctx, wait.ProjectID, wait.SessionID)
}

// ModelScreeningValuesIfCurrent returns project evidence without waiting for
// the credential index. It reports current=false when any admitted root of the
// project is not current.
func (b *Runtime) ModelScreeningValuesIfCurrent(ctx context.Context, projectID, sessionID string) ([]secretmatch.Remembered, bool, error) {
	if b.CredentialFiles != nil && projectID != "" {
		current, err := b.CredentialFiles.Current(ctx, projectID)
		if err != nil {
			return nil, false, err
		}
		if !current {
			return nil, false, nil
		}
	}
	service := b.Capabilities()
	if service == nil {
		return nil, true, nil
	}
	values, err := service.ScreeningValues(ctx, projectID, sessionID)
	if err != nil {
		return nil, false, err
	}
	return values, true, nil
}
