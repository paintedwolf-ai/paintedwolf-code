package oarcopy

import (
	"strings"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
)

func publishSocketReferences(facts, data map[string]any) {
	paths, _ := data["refused_socket_paths"].([]string)
	if values, ok := data["refused_socket_paths"].([]any); ok {
		for _, value := range values {
			if path, ok := value.(string); ok {
				paths = append(paths, path)
			}
		}
	}
	if code, _ := data["rejection_code"].(string); code == policycode.SandboxSocketPermitRequired.String() {
		if path, ok := data["path"].(string); ok {
			paths = append(append([]string(nil), paths...), path)
		}
	}
	PublishSocketReferences(facts, paths)
	ownPaths := stringList(data["refused_own_socket_paths"])
	ownRefs := stringList(data["own_socket_references"])
	if len(ownPaths) > 0 || len(ownRefs) > 0 {
		PublishOwnSocketReferences(facts, ownPaths, ownRefs)
	}
}

func stringList(raw any) []string {
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if s, ok := value.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// PublishSocketReferences states the whole endpoint references an external
// client uses for each socket path.
func PublishSocketReferences(facts map[string]any, paths []string) {
	var refs, urls []string
	for _, path := range paths {
		ref, url := confine.SocketEndpointReferences(path)
		if ref != "" {
			refs = append(refs, ref)
			urls = append(urls, url)
		}
	}
	facts["paintedwolf.socket_path_references"] = strings.Join(refs, "`, `")
	facts["paintedwolf.socket_url_references"] = strings.Join(urls, "`, `")
}

// PublishOwnSocketReferences states the whole endpoint references an external
// client uses for chat-owned sockets available without review.
func PublishOwnSocketReferences(facts map[string]any, paths, explicitRefs []string) {
	var refs, urls []string
	for _, path := range paths {
		ref, url := confine.SocketEndpointReferences(path)
		if ref != "" {
			refs = append(refs, ref)
			urls = append(urls, url)
		}
	}
	if len(explicitRefs) > 0 {
		refs = append([]string(nil), explicitRefs...)
	}
	facts["paintedwolf.own_socket_path_references"] = strings.Join(refs, "`, `")
	facts["paintedwolf.own_socket_url_references"] = strings.Join(urls, "`, `")
}
