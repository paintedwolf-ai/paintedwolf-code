package messageview

import (
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

// ProjectGuidanceIndexID is the message ID of the list of a project's guidance files.
const ProjectGuidanceIndexID = "host-project-guidance-index"

// ProjectGuidanceFile returns the root and path of the guidance file msg
// delivers. The list of guidance files delivers none.
func ProjectGuidanceFile(msg api.Message) (rootID, path string, ok bool) {
	if msg.ID == ProjectGuidanceIndexID || msg.RequestAssembly.Role != requestframe.ProjectGuidance || msg.Role != api.MessageRoleSystem ||
		msg.Origin != api.MessageOriginProject || msg.Authority.Effective() != api.ContentAuthorityDeveloper ||
		msg.TrustTier.Effective() != api.ContentTrustTierTrusted || len(msg.ContentParts) != 0 ||
		msg.SourceContext == nil || len(msg.SourceContext.Locations) != 1 {
		return "", "", false
	}
	loc := msg.SourceContext.Locations[0]
	if loc.RootID == "" || loc.Path == "" {
		return "", "", false
	}
	return loc.RootID, loc.Path, true
}
