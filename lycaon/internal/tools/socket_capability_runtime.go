package tools

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
)

// SocketCapabilityRuntime reads live AF_UNIX grants and manages ephemeral permits.
type SocketCapabilityRuntime interface {
	AppliedGrants(rootSessionID string) []confine.SocketGrant
	// ReplacedSockets names the requested paths that the chat was allowed to use
	// while another socket stood there.
	ReplacedSockets(rootSessionID string, requested []confine.SocketGrant) []string
	AuthorizedGrants(rootSessionID string, identity hitl.EffectPermitIdentity, actionDigest string, requested []confine.SocketGrant) []confine.SocketGrant
	IssuePermit(rootSessionID string, identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant)
	ConsumePermit(identity hitl.EffectPermitIdentity, actionDigest string, g confine.SocketGrant) (bool, error)
}

// DurableSocketSource supplies project/device exact AF_UNIX grants for the next
// boundary, keyed by project identity. Folders change under a project; the
// leases the person granted it do not.
type DurableSocketSource func(projectID string) []confine.SocketGrant
