package store

import (
	"context"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
)

// Prompt inputs are objects. A JSON string distinguishes a sealed entry.
const journalPrefix = "pw-recovery-v1:"

// RecoveryReentryJSON marks a protected input whose original bytes cannot be recovered.
const RecoveryReentryJSON = `"protected prompt requires re-entry"`

var ErrRecoveryInputUnavailable = errors.New("protected recovery input is unavailable on this device; re-enter the affected prompt")

func (s *sqlCore) recoveryDirectory() string {
	if s.dataDir != "" {
		return s.dataDir
	}
	return db.DataDir(s.db)
}

// Seal every recovery input before admission. Classification can change after
// SQLite has already committed the prompt and the provider asks for approval.
func (s *sqlCore) protectJournal(ctx context.Context, kind, id, project, session, raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !json.Valid([]byte(raw)) {
		return "", errors.New("invalid recovery input JSON")
	}
	aead, err := credentialstore.RecoveryCipher(ctx, s.recoveryDirectory(), credentialstore.NamespacePromptRecovery)
	if err != nil {
		return "", fmt.Errorf("protect journal input: %w", err)
	}
	return sealJournal(aead, kind, id, project, session, raw)
}

func sealJournal(aead cipher.AEAD, kind, id, project, session, raw string) (string, error) {
	binding, err := json.Marshal([4]string{kind, id, project, session})
	if err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nil, []byte(raw), binding)
	return `"` + journalPrefix + base64.RawStdEncoding.EncodeToString(sealed) + `"`, nil
}

func (s *sqlCore) openJournal(ctx context.Context, kind, id, project, session, value string) (string, error) {
	body, sealed := strings.CutPrefix(value, `"`+journalPrefix)
	if !sealed {
		return value, nil
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimSuffix(body, `"`))
	if err != nil {
		return RecoveryReentryJSON, nil //nolint:nilerr // An unreadable entry is represented by the reentry record.
	}
	aead, err := credentialstore.RecoveryCipher(ctx, s.recoveryDirectory(), credentialstore.NamespacePromptRecovery)
	if err != nil {
		return "", fmt.Errorf("open journal input: %w", err)
	}
	binding, err := json.Marshal([4]string{kind, id, project, session})
	if err != nil {
		return "", err
	}
	plain, err := aead.Open(nil, nil, data, binding)
	if err != nil {
		return RecoveryReentryJSON, nil //nolint:nilerr // An unreadable entry is represented by the reentry record.
	}
	return string(plain), nil
}
