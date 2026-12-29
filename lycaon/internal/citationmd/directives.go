package citationmd

import "strings"

func parseArtifact(body string) parsedNode {
	node := parsedNode{kind: KindArtifact}
	if !strings.HasPrefix(body, "artifact:") {
		return parsedNode{issue: IssueMalformedArtifact, kind: KindArtifact}
	}
	offset := 1 + len("artifact:")
	for _, raw := range strings.Split(body[len("artifact:"):], ",") {
		id := strings.TrimSpace(raw)
		if !artifactID.MatchString(id) {
			return parsedNode{issue: IssueMalformedArtifact, kind: KindArtifact}
		}
		start := offset + strings.Index(raw, id)
		node.members = append(node.members, parsedMember{kind: KindArtifact, start: start, end: start + len(id), artifact: id})
		offset += len(raw) + 1
	}
	return node
}

func parseRepair(body string) parsedNode {
	bad := parsedNode{issue: IssueMalformedRepair, kind: KindRepair}
	target, value, ok := strings.Cut(strings.TrimPrefix(body, "cite:"), "=>")
	target = strings.TrimSpace(target)
	value = strings.TrimSpace(value)
	if !ok || !strings.HasPrefix(body, "cite:") || !repairTarget.MatchString(target) || value == "" {
		return bad
	}
	repair := &Repair{Target: target}
	if strings.HasPrefix(value, "<") && strings.HasSuffix(value, ">") {
		repair.URL = value[1 : len(value)-1]
		if !isWebDestination(repair.URL) {
			return bad
		}
	} else {
		r := memberReader{body: value}
		citation, code := r.member()
		if code != "" || !r.done() {
			return bad
		}
		repair.Citation = citation
	}
	return parsedNode{kind: KindRepair, members: []parsedMember{{kind: KindRepair, repair: repair}}}
}
