package hitl

import (
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// GrantKey returns an empty, unusable identity when the action cannot be encoded.
// Arguments stay out of the ledger because they may contain credentials.
func GrantKey(action ProposedAction) identitykey.Key {
	var args []byte
	var err error
	if action.Invocation.NativeInputs != nil {
		exact, ok := action.Invocation.NativeInputs.grantArguments(action.Invocation.Tool)
		if !ok {
			return ""
		}
		args = []byte("native_review\x00" + exact)
	} else {
		args, err = json.Marshal(grantIdentityArgs(action.Invocation.Tool, action.Invocation.Args))
		if err != nil {
			return ""
		}
	}
	roots := append([]string(nil), action.Execution.Contained.Roots...)
	for i := range roots {
		if strings.TrimSpace(roots[i]) == "" {
			roots[i] = ""
		}
	}
	sort.Strings(roots)
	hostResources := canonicalIDs(action.Resources.HostResources)
	families := canonicalIDs(action.Resources.HostResourceFamilies)
	packageIdentity := packageExecutionIdentity(action)
	boundary, err := json.Marshal(struct {
		FSJailed bool     `json:"fs_jailed"`
		Egress   string   `json:"egress"`
		Roots    []string `json:"roots"`
	}{
		FSJailed: action.Execution.Contained.FSJailed,
		Egress:   strings.TrimSpace(action.Execution.Contained.Egress),
		Roots:    roots,
	})
	if err != nil {
		return ""
	}
	tool, err := identitykey.Of(action.Invocation.Tool)
	if err != nil {
		return ""
	}
	projectDir := action.Scope.ProjectDir
	if strings.TrimSpace(projectDir) == "" {
		projectDir = ""
	}
	identity := tool.With(projectDir, string(args),
		strings.Join(hostResources, "\x1f"), strings.Join(families, "\x1f"), string(boundary),
		packageIdentity)
	// A row's files come from its service and are not among the arguments.
	if row := action.Invocation.Row; row != nil && len(row.Files) > 0 {
		files := make([]string, 0, len(row.Files))
		for _, file := range row.Files {
			files = append(files, strconv.FormatBool(file.Write)+"\x00"+file.Path)
		}
		sort.Strings(files)
		identity = identity.With("row_files:" + strings.Join(files, "\x1f"))
	}
	// Bind reviewed socket authority independently of applied profile overlays.
	if len(action.Sockets.SocketGrants) != 0 {
		sockets := make([]string, 0, len(action.Sockets.SocketGrants))
		for _, grant := range action.Sockets.SocketGrants {
			sockets = append(sockets, grant.ApprovedPath+"\x00"+grant.ResolvedPath+"\x00"+grant.Binding.Key())
		}
		sort.Strings(sockets)
		identity = identity.With("socket_authority:" + strings.Join(sockets, "\x1f"))
	}
	if action.Execution.ProcessAccess != "" {
		raw, err := json.Marshal(action.Execution.ProcessTargets)
		if err != nil {
			return ""
		}
		identity = identity.With("process:" + string(action.Execution.ProcessAccess) + string(raw))
	}
	if action.Execution.ExecutionBoundaryDigest != "" {
		identity = identity.With("execution:" + action.Execution.ExecutionBoundaryDigest)
	}
	if action.Execution.Contained.ProcessControl {
		identity = identity.With("process_control")
	}
	if action.Execution.Contained.CredentialStore {
		identity = identity.With("credential_store")
	}
	if action.Execution.Contained.HostExecution {
		identity = identity.With("host_execution")
	}
	if action.Mutations.Repositories > 0 {
		if strings.TrimSpace(action.Invocation.ActionID) == "" {
			return ""
		}
		identity = identity.With("repositories:" + action.Invocation.ActionID)
	}
	if action.Mutations.RecoveryLoss {
		if strings.TrimSpace(action.Invocation.ActionID) == "" {
			return ""
		}
		identity = identity.With("recovery_loss:" + action.Invocation.ActionID)
	}
	if len(action.Mutations.FileChanges) > 0 {
		changes, err := json.Marshal(action.Mutations.FileChanges)
		if err != nil {
			return ""
		}
		identity = identity.With(string(changes))
	}
	if len(action.Mutations.AgentPolicy) > 0 {
		identity = identity.With(strings.Join(canonicalIDs(AgentPolicyPaths(action.Mutations.AgentPolicy)), "\x1f"))
	}
	return identity.Digest("action_")
}

// ExactApprovalKey identifies what an exact approval holds for: the action, and
// the files of it that a path rule asks about.
func ExactApprovalKey(action ProposedAction) string {
	key := GrantKey(action)
	if len(action.Invocation.RuledFiles) == 0 {
		return key.String()
	}
	return key.With(canonicalIDs(action.Invocation.RuledFiles)...).Digest("action_").String()
}

func packageExecutionIdentity(action ProposedAction) string {
	if action.Execution.PackageExecution == nil {
		return ""
	}
	identities := make([]string, 0, len(action.Execution.PackageExecution.Packages))
	for _, pkg := range action.Execution.PackageExecution.Packages {
		identities = append(identities, pkg.ExactIdentity())
	}
	sort.Strings(identities)
	return strings.TrimSpace(action.Execution.PackageExecution.Manager) + "\x1e" +
		string(action.Execution.PackageExecution.Operation) + "\x1e" + strings.Join(identities, "\x1d")
}

// grantIdentityArgs normalizes grant identity without changing the invocation.
func grantIdentityArgs(tool string, args map[string]any) map[string]any {
	if len(args) == 0 {
		return args
	}
	neutral := toolcontract.GrantIdentityNeutralArgs(tool)
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = value
	}
	for _, key := range neutral {
		delete(out, key)
	}
	if request, ok := out["capability_request"].(map[string]any); ok {
		out["capability_request"] = canonicalCapabilityRequest(request)
	}
	return out
}

// Declared destinations are a set in the egress boundary.
func canonicalCapabilityRequest(request map[string]any) map[string]any {
	out := make(map[string]any, len(request))
	for key, value := range request {
		out[key] = value
	}
	switch direct := out["direct_ip"].(type) {
	case []any:
		out["direct_ip"] = sortedStringList(direct)
	case map[string]any:
		narrowed := make(map[string]any, len(direct))
		for key, value := range direct {
			narrowed[key] = value
		}
		if declared, ok := narrowed["declared_destinations"].([]any); ok {
			narrowed["declared_destinations"] = sortedStringList(declared)
		}
		out["direct_ip"] = narrowed
	}
	return out
}

// sortedStringList orders a homogeneous string list and leaves any other shape
// alone, so a malformed request still reaches its own rejection unchanged.
func sortedStringList(values []any) []any {
	strs := make([]string, 0, len(values))
	for _, value := range values {
		s, ok := value.(string)
		if !ok {
			return values
		}
		strs = append(strs, s)
	}
	sort.Strings(strs)
	out := make([]any, 0, len(strs))
	for _, s := range strs {
		out = append(out, s)
	}
	return out
}

func canonicalIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
