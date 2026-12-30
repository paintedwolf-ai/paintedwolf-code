// Package recordaccess decides which host records an invocation may read.
package recordaccess

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// ErrUnavailable withholds records when the tool profile cannot be read.
var ErrUnavailable = errors.New("host records authority unavailable")

// Profiles narrows record kinds by the invocation's effective profile.
type Profiles interface {
	ProfileRecordsReach(ctx context.Context, sessionID, profileID string, scope recordrelations.CommandScope, top recordrelations.Topology) (recordrelations.Reach, bool)
}

// Reach is the one decision on which host records this invocation may read.
// SQL, Python and version files all take it from here.
func Reach(ctx context.Context, tc tools.ToolContext, profiles Profiles) (recordrelations.Reach, error) {
	if profiles == nil {
		return recordrelations.Reach{}, ErrUnavailable
	}
	reach, ok := profiles.ProfileRecordsReach(ctx, tc.Identity.SessionID, tc.ProfileID(), tc.Source.CommandScope, Topology(tc))
	if !ok {
		return recordrelations.Reach{}, ErrUnavailable
	}
	return reach, nil
}

// OutsideRecords refuses request, a part of a program whose reader reaches only
// host records and skill files.
func OutsideRecords(tc tools.ToolContext, request string) *toolrejection.ToolReject {
	return &toolrejection.ToolReject{
		Code: policycode.CommandRecordsNotAvailable,
		Data: map[string]any{
			"records_outside": request,
			"records_reader":  recordrelations.Reach{Topology: Topology(tc)}.ReaderRole(),
		},
		NoFallback: true,
	}
}
