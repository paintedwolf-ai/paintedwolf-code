package toolrejection

import (
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
)

// SecretCapabilityReject maps a managed secret's lifecycle state that refuses
// its use. Other errors report false.
func SecretCapabilityReject(err error) (*ToolReject, bool) {
	switch {
	case errors.Is(err, secretcap.ErrTooManyReferences):
		reject := &ToolReject{Code: policycode.SecretReferenceLimit, Retryable: true}
		var limit *secretcap.ReferenceLimitError
		if errors.As(err, &limit) {
			reject.Data = map[string]any{"secret_reference_count": limit.Count, "secret_reference_limit": limit.Limit}
		}
		return reject, true
	case errors.Is(err, secretcap.ErrNotFound):
		return &ToolReject{Code: policycode.SecretReferenceNotFound, Retryable: true}, true
	case errors.Is(err, secretcap.ErrNotVisible):
		return &ToolReject{Code: policycode.SecretReferenceOutOfScope, Retryable: true}, true
	case errors.Is(err, secretcap.ErrRevoked):
		return &ToolReject{Code: policycode.SecretReferenceRevoked, Retryable: true}, true
	case errors.Is(err, secretcap.ErrAgentUseExpired):
		return &ToolReject{Code: policycode.SecretReferenceAgentUseExpired, Retryable: true}, true
	case errors.Is(err, secretcap.ErrValueMissing):
		return &ToolReject{Code: policycode.SecretReferenceValueUnavailable}, true
	}
	return nil, false
}

// IsSecretCapabilityCode reports whether code is a SecretCapabilityReject code.
func IsSecretCapabilityCode(code string) bool {
	switch code {
	case policycode.SecretReferenceLimit.String(), policycode.SecretReferenceNotFound.String(), policycode.SecretReferenceOutOfScope.String(), policycode.SecretReferenceRevoked.String(),
		policycode.SecretReferenceAgentUseExpired.String(), policycode.SecretReferenceValueUnavailable.String():
		return true
	}
	return false
}
