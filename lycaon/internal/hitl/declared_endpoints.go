package hitl

import (
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/pkg/api"
)

// BindDeclaredEndpoints derives the review, action identity and boundary permit
// from the same provider catalog snapshot.
func BindDeclaredEndpoints(hosts []string, contained *Contained) (*DeclaredEndpoints, map[string]any) {
	hosts = confine.NormalizeDeclaredHosts(hosts)
	digest, count := confine.DeclaredHostsDigest(hosts)
	contained.DeclaredHostsDigest = digest
	contained.DeclaredHostCount = count
	declared := &DeclaredEndpoints{
		Hosts: hosts, HostCount: count, Digest: digest, Source: DeclaredEndpointProviderCatalog,
	}
	return declared, map[string]any{
		"hosts": hosts, "host_count": count, "declared_hosts_digest": digest,
	}
}

func (d *DeclaredEndpoints) approvalSubject(title string, action ProposedAction) (ApprovalSubject, error) {
	hosts := confine.NormalizeDeclaredHosts(d.Hosts)
	digest, count := confine.DeclaredHostsDigest(hosts)
	args := action.Invocation.Args
	requested, ok := args["hosts"].([]string)
	_, singular := args["host"]
	permit := action.Execution.Contained
	if action.Invocation.Tool != "network" || singular || !ok || d.Source != DeclaredEndpointProviderCatalog ||
		count == 0 || !slices.Equal(hosts, d.Hosts) || !slices.Equal(hosts, requested) ||
		count != d.HostCount || count != args["host_count"] || count != permit.DeclaredHostCount ||
		digest != d.Digest || digest != args["declared_hosts_digest"] || digest != permit.DeclaredHostsDigest {
		return ApprovalSubject{}, fmt.Errorf("declared destinations do not match the network action and boundary")
	}
	targets := make([]ApprovalTarget, 0, count)
	for _, host := range hosts {
		targets = append(targets, ApprovalTarget{Kind: api.ApprovalTargetKindDestination, Label: host})
	}
	return ApprovalSubject{Kind: ApprovalSubjectDestinationSet, Title: firstNonEmpty(title, "Allow configured endpoints"), Targets: targets}, nil
}
