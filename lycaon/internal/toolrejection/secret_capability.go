package toolrejection

import (
	"errors"

	"github.com/lycaon/lycaon/internal/secretcap"
)

const (
	SecretReferenceOutsideSinkCode      = "SECRET_REFERENCE_OUTSIDE_SINK"
	SecretReferenceUnavailableCode      = "SECRET_REFERENCE_UNAVAILABLE"
	SecretReferenceFailedCode           = "SECRET_REFERENCE_FAILED"
	SecretReferenceLimitCode            = "SECRET_REFERENCE_LIMIT"
	SecretReferenceNotFoundCode         = "SECRET_REFERENCE_NOT_FOUND"
	SecretReferenceOutOfScopeCode       = "SECRET_REFERENCE_OUT_OF_SCOPE"
	SecretReferenceRevokedCode          = "SECRET_REFERENCE_REVOKED"
	SecretReferenceAgentUseExpiredCode  = "SECRET_REFERENCE_AGENT_USE_EXPIRED"
	SecretReferenceValueUnavailableCode = "SECRET_REFERENCE_VALUE_UNAVAILABLE"
)

// SecretCapabilityReject maps a managed secret's lifecycle state that refuses
// its use. Other errors report false.
func SecretCapabilityReject(err error) (*ToolReject, bool) {
	switch {
	case errors.Is(err, secretcap.ErrTooManyReferences):
		reject := &ToolReject{Code: SecretReferenceLimitCode, Retryable: true}
		var limit *secretcap.ReferenceLimitError
		if errors.As(err, &limit) {
			reject.Data = map[string]any{"secret_reference_count": limit.Count, "secret_reference_limit": limit.Limit}
		}
		return reject, true
	case errors.Is(err, secretcap.ErrNotFound):
		return &ToolReject{Code: SecretReferenceNotFoundCode, Retryable: true}, true
	case errors.Is(err, secretcap.ErrNotVisible):
		return &ToolReject{Code: SecretReferenceOutOfScopeCode, Retryable: true}, true
	case errors.Is(err, secretcap.ErrRevoked):
		return &ToolReject{Code: SecretReferenceRevokedCode, Retryable: true}, true
	case errors.Is(err, secretcap.ErrAgentUseExpired):
		return &ToolReject{Code: SecretReferenceAgentUseExpiredCode, Retryable: true}, true
	case errors.Is(err, secretcap.ErrValueMissing):
		return &ToolReject{Code: SecretReferenceValueUnavailableCode}, true
	}
	return nil, false
}

// IsSecretCapabilityCode reports whether code is a SecretCapabilityReject code.
func IsSecretCapabilityCode(code string) bool {
	switch code {
	case SecretReferenceLimitCode, SecretReferenceNotFoundCode, SecretReferenceOutOfScopeCode, SecretReferenceRevokedCode,
		SecretReferenceAgentUseExpiredCode, SecretReferenceValueUnavailableCode:
		return true
	}
	return false
}
