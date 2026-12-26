package confine

import (
	"path/filepath"
	"slices"
	"strings"
)

// AccessReviewAnswer is how a review of refused access stands.
type AccessReviewAnswer string

const (
	AccessApproved AccessReviewAnswer = "approved"
	AccessDeclined AccessReviewAnswer = "declined"
	AccessPending  AccessReviewAnswer = "pending"
)

// AccessReview is the answer to the review of one refused path. A review that
// ended without a decision has none.
type AccessReview struct {
	Access FilesystemAccess
	// Path is the refusal's ReviewPath.
	Path   string
	Answer AccessReviewAnswer
	// Guidance is direction the person attached to a declined review.
	Guidance string
}

// ReviewPath is the path a review of the refusal names; empty when no
// after-refusal review covers it.
func (r SandboxRefusal) ReviewPath() string {
	if r.Recovery != RecoverWriteRoot && r.Recovery != RecoverReadPath ||
		!filepath.IsAbs(r.Target) || strings.HasSuffix(r.Target, " (deleted)") {
		return ""
	}
	switch r.Layer {
	case FloorReadConfigured, FloorReadKeyMaterial, FloorProtected:
		return r.Target
	case FloorOutsideWriteRoots, FloorBaseline:
		if r.ReviewsDirectoryCreation() {
			return r.Target
		}
		return r.Layer.Recovery().GrantPath(r.Target)
	default:
		return ""
	}
}

// ReviewAccess is the access a review of the refusal grants.
func (r SandboxRefusal) ReviewAccess() FilesystemAccess {
	if r.Recovery == RecoverReadPath {
		return AccessRead
	}
	return AccessWrite
}

// UnansweredRefusals are the refusals no answered review covers.
func (o Observation) UnansweredRefusals() SandboxRefusals {
	if len(o.Reviews) == 0 {
		return o.Refusals
	}
	out := o.Refusals
	out.Refusals = slices.DeleteFunc(slices.Clone(o.Refusals.Refusals), func(refusal SandboxRefusal) bool {
		path := refusal.ReviewPath()
		return path != "" && slices.ContainsFunc(o.Reviews, func(review AccessReview) bool {
			return review.Path == path && review.Access == refusal.ReviewAccess()
		})
	})
	return out
}

func mergeReviews(a, b []AccessReview) []AccessReview {
	out := slices.Clone(a)
	for _, review := range b {
		if !slices.Contains(out, review) {
			out = append(out, review)
		}
	}
	return out
}
