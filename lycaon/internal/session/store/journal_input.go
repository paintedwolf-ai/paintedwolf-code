package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/pkg/api"
)

// Prompt inputs are objects. A JSON string distinguishes a sealed entry.
const journalPrefix = "pw-recovery-v1:"

// RecoveryReentryJSON marks a protected input whose original bytes cannot be recovered.
const RecoveryReentryJSON = `"protected prompt requires re-entry"`

var ErrRecoveryInputUnavailable = errors.New("protected recovery input is unavailable on this device; re-enter the affected prompt")

// journalNeedsProtection screens decoded strings, including nested content parts.
func journalNeedsProtection(ctx context.Context, raw string) (bool, error) {
	if raw == "" {
		return false, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if value, ok := token.(string); ok && screenMessageForStore(ctx, api.Message{Role: api.MessageRoleUser, Content: value}).Content != value {
			return true, nil
		}
	}
}

func (s *sqlCore) protectJournal(ctx context.Context, kind, id, project, session, raw string) (string, error) {
	needed, err := journalNeedsProtection(messageScreenContext(ctx, project, session), raw)
	if err != nil || !needed {
		return raw, err
	}
	aead, err := credentialstore.RecoveryCipher(s.dataDir, credentialstore.NamespacePromptRecovery)
	if err != nil {
		return "", fmt.Errorf("protect journal input: %w", err)
	}
	binding, err := json.Marshal([4]string{kind, id, project, session})
	if err != nil {
		return "", err
	}
	sealed := aead.Seal(nil, nil, []byte(raw), binding)
	return `"` + journalPrefix + base64.RawStdEncoding.EncodeToString(sealed) + `"`, nil
}

func (s *sqlCore) openJournal(kind, id, project, session, value string) (string, error) {
	body, sealed := strings.CutPrefix(value, `"`+journalPrefix)
	if !sealed {
		return value, nil
	}
	data, err := base64.RawStdEncoding.DecodeString(strings.TrimSuffix(body, `"`))
	if err != nil {
		return RecoveryReentryJSON, nil
	}
	aead, err := credentialstore.RecoveryCipher(s.dataDir, credentialstore.NamespacePromptRecovery)
	if err != nil {
		return "", fmt.Errorf("open journal input: %w", err)
	}
	binding, err := json.Marshal([4]string{kind, id, project, session})
	if err != nil {
		return "", err
	}
	plain, err := aead.Open(nil, nil, data, binding)
	if err != nil {
		return RecoveryReentryJSON, nil
	}
	return string(plain), nil
}
