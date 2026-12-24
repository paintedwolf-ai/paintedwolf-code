package secretcap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/workcount"
)

// ReplaceValueRequest names a capability and its next value.
type ReplaceValueRequest struct {
	ProjectID, Reference, Value string
}

// ReplaceValue changes the current value while retaining screening history.
func (s *Service) ReplaceValue(ctx context.Context, req ReplaceValueRequest) (Metadata, error) {
	defer s.repository.invalidateScreening(ctx, req.ProjectID)
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()

	row, err := s.repository.projectRow(ctx, s.repository.queries, req.ProjectID, req.Reference)
	if err != nil {
		return Metadata{}, err
	}
	if row.RevokedAt.Valid {
		return Metadata{}, ErrRevoked
	}
	// A jar's values reach services through the jar, never through a reviewed
	// release, so its document stays host-maintained; a person ends one.
	if IsJarManagedSecretOrigin(row.Origin) {
		return Metadata{}, fmt.Errorf("%w: a jar is kept from service responses; revoke it instead", ErrInvalidPut)
	}
	if err := validateValue(req.Value); err != nil {
		return Metadata{}, err
	}
	// Every replacement creates a version, so the response does not disclose value equality.
	current, hasCurrent, err := s.repository.currentVersion(ctx, row.ID)
	if err != nil {
		return Metadata{}, err
	}
	// A person supplied the replacement bytes, whatever produced the first value.
	if err := s.repository.replaceOnto(ctx, row, current, hasCurrent, CustodyPerson, req.Value, nil); err != nil {
		return Metadata{}, err
	}
	s.repository.screeningGeneration.Add(1)
	return s.repository.metadataRow(ctx, row)
}

// replaceOnto swaps the current version in one metadata transaction. custody
// names who supplied the new bytes.
func (s *repository) replaceOnto(
	ctx context.Context, row db.ManagedSecrets, current db.ManagedSecretVersions, hasCurrent bool,
	custody Custody, value string, record func(*db.Queries) error,
) error {
	next, err := s.queries.NextManagedSecretVersion(ctx, row.ID)
	if err != nil {
		return err
	}
	valueID := uuid.NewString()
	if err := s.protectDurableVersion(valueID, identityOf(row), value); err != nil {
		return err
	}
	if err := s.values.put(valueID, protectedValue{Custody: custody, Value: value}); err != nil {
		return fmt.Errorf("store managed secret: %w", err)
	}
	stamp := timelayout.Format(s.now())
	err = s.inTx(ctx, func(q *db.Queries) error {
		if hasCurrent {
			if err := q.RetireManagedSecretVersion(ctx, db.RetireManagedSecretVersionParams{
				RetiredAt: nullable(stamp), ID: current.ID,
			}); err != nil {
				return fmt.Errorf("retire managed secret version: %w", err)
			}
		}
		if err := q.CreateManagedSecretVersion(ctx, db.CreateManagedSecretVersionParams{
			ID: valueID, SecretID: row.ID, Version: next, CreatedAt: stamp,
		}); err != nil {
			return err
		}
		if record != nil {
			return record(q)
		}
		return nil
	})
	if err != nil {
		_ = s.values.delete(valueID)
		return err
	}
	if hasCurrent {
		s.retireDurable(func(versionID string, _ secretIdentity) bool { return versionID == current.ID })
	}
	return nil
}

func (s *repository) currentVersion(ctx context.Context, secretID string) (db.ManagedSecretVersions, bool, error) {
	row, err := s.queries.GetCurrentManagedSecretVersion(ctx, secretID)
	switch {
	case err == nil:
		return row, true, nil
	case errors.Is(err, sql.ErrNoRows):
		return db.ManagedSecretVersions{}, false, nil
	default:
		return db.ManagedSecretVersions{}, false, err
	}
}

// RememberProjectValues refreshes screening with every retained project value.
func (s *Service) RememberProjectValues(ctx context.Context, projectID, chatSessionID string) error {
	projectID = strings.TrimSpace(projectID)
	chatSessionID = strings.TrimSpace(chatSessionID)
	if projectID == "" || chatSessionID == "" || s.repository.remember == nil {
		return nil
	}
	values, err := s.ScreeningValues(ctx, projectID, chatSessionID)
	if err != nil {
		return err
	}
	s.repository.remember(chatSessionID, values)
	return nil
}

// ScreeningValues returns project evidence for a chat's screens. A reference
// attaches only to a capability the chat may spend; an empty chat admits only
// project references. A live value that cannot be read is an error, because no
// screen can recognize it.
func (s *Service) ScreeningValues(ctx context.Context, projectID, chatSessionID string) ([]secretmatch.Remembered, error) {
	projectID = strings.TrimSpace(projectID)
	now := s.repository.now()
	values, unreadable, err := s.screeningValues(ctx, projectID, func(row db.ManagedSecrets) bool {
		return visible(row, projectID, chatSessionID) == nil && !agentUseEnded(row.AgentUseEndsAt, now)
	})
	if err != nil {
		return nil, err
	}
	if len(unreadable) > 0 {
		return nil, unreadableIssue(unreadable)
	}
	return values, nil
}

// ReviewScreeningValues returns project evidence for people reviewing project
// text. Every live capability carries its reference, whichever chat it serves.
// Their own files stay readable while a stored value is not.
func (s *Service) ReviewScreeningValues(ctx context.Context, projectID string) ([]secretmatch.Remembered, error) {
	values, _, err := s.screeningValues(ctx, strings.TrimSpace(projectID), func(db.ManagedSecrets) bool { return true })
	return values, err
}

// unreadableIssue tells a person what the project's requests wait for. Any
// request may carry the value, because nothing says where it went.
func unreadableIssue(rows []db.ManagedSecrets) *projectroot.CoverageIssue {
	parts := make([]string, len(rows))
	for i, row := range rows {
		action := "Restore its value or revoke it"
		if IsJarManagedSecretOrigin(row.Origin) {
			action = "Revoke it"
		}
		parts[i] = fmt.Sprintf("Secret %q can't be read, so requests can't be checked for it. %s in the project's secrets.", row.Name, action)
	}
	return &projectroot.CoverageIssue{
		Message: strings.Join(parts, " "),
		Reason:  projectroot.CoverageReasonScreeningIncomplete,
		Cause:   ErrValueMissing,
	}
}

// screeningValues retains every stored version: retired bytes stay evidence.
// unreadable names the live values it could not read.
func (s *Service) screeningValues(
	ctx context.Context, projectID string, spends func(db.ManagedSecrets) bool,
) (evidence []secretmatch.Remembered, unreadable []db.ManagedSecrets, err error) {
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()
	if projectID == "" {
		return nil, nil, nil
	}
	rows, err := s.repository.queries.ListProjectManagedSecrets(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	versions, err := s.repository.queries.ListProjectManagedSecretVersions(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	bySecret := make(map[string][]db.ManagedSecretVersions, len(rows))
	for _, version := range versions {
		bySecret[version.SecretID] = append(bySecret[version.SecretID], version)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		row := rows[i]
		owner, spent := identityOf(row), spends(row)
		for _, version := range bySecret[row.ID] {
			values, _, err := s.repository.storedEvidence(owner, version.ID, standingOf(row, version, spent))
			if err != nil {
				unreadable = append(unreadable, row)
				continue
			}
			evidence = append(evidence, values...)
		}
	}
	return evidence, unreadable, nil
}

// rememberValue offers a value its chat just spent back to that chat's screens.
func (s *repository) rememberValue(chatSessionID, name, id, value string) {
	if s.remember == nil || strings.TrimSpace(chatSessionID) == "" {
		return
	}
	s.remember(chatSessionID, []secretmatch.Remembered{managedScreeningValue(name, id, value, standingReferenced)})
}

// ProjectRemoval returns value cleanup to run after project deletion.
func (s *Service) ProjectRemoval(ctx context.Context, projectID string) (func() error, error) {
	ids, err := s.repository.queries.ListManagedSecretVersionIDsForProject(ctx, strings.TrimSpace(projectID))
	if err != nil {
		return nil, err
	}
	return func() error {
		s.repository.mutationMu.Lock()
		defer s.repository.mutationMu.Unlock()
		for _, id := range ids {
			if err := s.repository.values.delete(id); err != nil {
				return fmt.Errorf("remove project secret value: %w", err)
			}
			s.repository.forgetDurableVersion(id)
		}
		return nil
	}, nil
}

// DiscardCreated removes a newly created capability after its operation fails.
func (s *Service) DiscardCreated(ctx context.Context, projectID, reference string) error {
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()

	id, err := ParseReference(reference)
	if err != nil {
		return err
	}
	row, err := s.repository.queries.GetManagedSecret(ctx, id)
	if err != nil {
		return err
	}
	if row.ProjectID != strings.TrimSpace(projectID) {
		return ErrNotVisible
	}
	ids, err := s.repository.queries.ListManagedSecretVersionIDsForSecret(ctx, id)
	if err != nil {
		return err
	}
	removed, err := s.repository.queries.DeleteManagedSecret(ctx, db.DeleteManagedSecretParams{
		ID: id, ProjectID: row.ProjectID,
	})
	if err != nil {
		return err
	}
	if removed != 1 {
		return ErrNotFound
	}
	for _, valueID := range ids {
		if err := s.repository.values.delete(valueID); err != nil {
			return fmt.Errorf("remove discarded secret value: %w", err)
		}
		s.repository.forgetDurableVersion(valueID)
	}
	return nil
}

// Reconcile deletes protected values with no version to name them.
func (s *Service) Reconcile(ctx context.Context) error {
	s.repository.mutationMu.Lock()
	defer s.repository.mutationMu.Unlock()

	ids, err := s.repository.queries.ListManagedSecretVersionIDs(ctx)
	if err != nil {
		return err
	}
	known := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		known[id] = struct{}{}
	}
	for _, id := range s.repository.values.ids() {
		if _, ok := known[id]; ok {
			continue
		}
		if err := s.repository.values.delete(id); err != nil {
			return fmt.Errorf("remove orphaned secret value: %w", err)
		}
	}
	return s.repository.restoreDurableEvidence(ctx)
}

// RunMaintenance periodically removes value-store orphans.
func (s *Service) RunMaintenance(ctx context.Context) error {
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("secretcap.Service.RunMaintenance", maintenanceInterval)
	defer tick.Stop()
	for {
		if err := s.Reconcile(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}
