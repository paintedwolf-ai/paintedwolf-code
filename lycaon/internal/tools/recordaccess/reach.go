// Package recordaccess decides which host records an invocation may read.
package recordaccess

import (
	"context"
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/tools"
)

// ErrUnavailable withholds records when the tool profile cannot be read.
var ErrUnavailable = errors.New("host records authority unavailable")

// Profiles narrows record kinds by the invocation's effective profile.
type Profiles interface {
	ProfileRecordsReach(ctx context.Context, sessionID, profileID string, top recordrelations.Topology) (recordrelations.Reach, bool)
}

// Reach is the one decision on which host records this invocation may read.
// SQL, Python and version files all take it from here.
func Reach(ctx context.Context, tc tools.ToolContext, profiles Profiles) (recordrelations.Reach, error) {
	if profiles == nil {
		return recordrelations.Reach{}, ErrUnavailable
	}
	reach, ok := profiles.ProfileRecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), Topology(tc))
	if !ok {
		return recordrelations.Reach{}, ErrUnavailable
	}
	// A narrower profile must not hide work already in progress. This does
	// not widen row visibility or the profile used to admit a new round.
	if !reach.AllowedKind(recordrelations.CoordinationKind) && tc.Host.CoordinationOpen != nil {
		open, err := tc.Host.CoordinationOpen(ctx)
		if err != nil {
			return recordrelations.Reach{}, err
		}
		if open {
			reach.Kinds = maps.Clone(reach.Kinds)
			reach.Kinds[recordrelations.CoordinationKind] = true
		}
	}
	return reach, nil
}
