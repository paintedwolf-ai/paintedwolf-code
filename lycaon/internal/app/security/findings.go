package security

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/storedtext"
)

// findings seals what only memory knows for the sweep that needs it. A finding
// gets no name or standing by this, unlike a managed secret.
type findings struct{ *Runtime }

// finding is what the matcher needs to mask a value again.
type finding struct {
	Secret         string                      `json:"secret"`
	RuleID         string                      `json:"rule_id"`
	Title          string                      `json:"title"`
	Origin         string                      `json:"origin"`
	Source         secretmatch.RedactionSource `json:"source"`
	NonDisclosable bool                        `json:"non_disclosable"`
}

// foundValues are a chat's values that a restart would lose.
func (b *Runtime) foundValues(projectID, rootSessionID string) []secretharvest.Value {
	restored := b.restoredValues(projectID)
	var found []secretharvest.Value
	for _, value := range b.Harvest.ValuesFor(rootSessionID) {
		if !restored[value.Fingerprint] && !secretmatch.IsManagedRule(value.RuleID) {
			found = append(found, value)
		}
	}
	return found
}

func nameFound(values []secretharvest.Value) string {
	if len(values) == 0 {
		return ""
	}
	names := make([]secretmatch.SecretFingerprint, len(values))
	for i, value := range values {
		names[i] = value.Fingerprint
	}
	slices.Sort(names)
	return nameOf(names)
}

func (f findings) Seal(ctx context.Context, projectID, rootSessionID string) ([]byte, string, error) {
	values := f.foundValues(projectID, rootSessionID)
	if len(values) == 0 {
		return nil, "", nil
	}
	kept := make([]finding, len(values))
	for i, value := range values {
		kept[i] = finding{
			Secret: value.Secret(), RuleID: value.RuleID, Title: value.Title, Origin: value.Container,
			Source: value.Source, NonDisclosable: value.NonDisclosable,
		}
	}
	plain, err := json.Marshal(kept) // #nosec G117 -- Sealed before it leaves this function.
	if err != nil {
		return nil, "", err
	}
	aead, err := credentialstore.RecoveryCipher(ctx, db.DataDir(f.database), credentialstore.NamespaceSweepFindings)
	if err != nil {
		return nil, "", err
	}
	return aead.Seal(nil, nil, plain, []byte(rootSessionID)), nameFound(values), nil
}

func (f findings) Open(ctx context.Context, rootSessionID string, sealed []byte) error {
	aead, err := credentialstore.RecoveryCipher(ctx, db.DataDir(f.database), credentialstore.NamespaceSweepFindings)
	if err != nil {
		return err
	}
	plain, err := aead.Open(nil, nil, sealed, []byte(rootSessionID))
	if err != nil {
		return errors.Join(storedtext.ErrUnreadable, err)
	}
	var kept []finding
	if err := json.Unmarshal(plain, &kept); err != nil {
		return errors.Join(storedtext.ErrUnreadable, err)
	}
	values := make([]secretmatch.Remembered, len(kept))
	for i, value := range kept {
		values[i] = secretmatch.Remembered{
			Secret: value.Secret, RuleID: value.RuleID, Title: value.Title, Origin: value.Origin,
			Source: value.Source, NonDisclosable: value.NonDisclosable,
		}
	}
	f.Harvest.Restore(rootSessionID, values...)
	return nil
}
