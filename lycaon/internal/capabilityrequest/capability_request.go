package capabilityrequest

import (
	"errors"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Direct-IP declaration bounds.
const (
	MaxDirectIPDeclaredDestinations = 16
	MaxDirectIPDeclaredBytes        = 256
)

// DirectIPRequest declares one-action direct outbound access.
type DirectIPRequest struct {
	// DeclaredDestinations are unobserved display and audit context.
	DeclaredDestinations []string
}

// LocalListenRequest is the optional chat-scoped local listener request.
// Declared ports narrow the grant; empty asks for any local port.
type LocalListenRequest struct {
	Ports []uint16
}

// LoopbackConnectRequest declares chat-scoped local outbound access.
type LoopbackConnectRequest struct {
	Ports []uint16
}

// MaxLocalListenPorts bounds capability_request.local_listen.ports.
const MaxLocalListenPorts = 8

// MaxReadPaths bounds the exact protected paths in one capability request.
const MaxReadPaths = 32

// MaxWriteRoots bounds the write roots in one capability request.
const MaxWriteRoots = 32

// MaxLoopbackConnectPorts bounds capability_request.loopback_connect.ports.
const MaxLoopbackConnectPorts = 8

// CapabilityRequest declares structured execution authority.
type CapabilityRequest struct {
	ProcessControl  bool
	CredentialStore bool
	HostExecution   bool
	HostResources   []string
	SocketPaths     []string
	// DirectIP preserves an explicit request, including an empty object.
	DirectIP *DirectIPRequest
	// LocalListen is non-nil when the model asked for listener authority (including {}).
	LocalListen *LocalListenRequest
	// LoopbackConnect is non-nil when the model asked to connect to a local service (including {}).
	LoopbackConnect *LoopbackConnectRequest
	// WriteRoots lists absolute write roots requested before the process starts.
	WriteRoots []string
	// DirectoryWriteRoots are write roots explicitly marked as directories.
	DirectoryWriteRoots []string
	// ReadPaths lists exact protected paths this invocation must read.
	ReadPaths []string
}

// ParseCapabilityRequest canonicalizes capability_request from tool arguments.
func ParseCapabilityRequest(args map[string]any) (*CapabilityRequest, *toolrejection.ToolReject) {
	if args == nil {
		return nil, nil
	}
	raw, ok := args["capability_request"]
	if !ok || raw == nil {
		return nil, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": "capability_request must be an object",
		})
	}
	if len(obj) == 0 {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": "capability_request must not be empty",
		})
	}
	for key := range obj {
		if !toolcontract.IsCapabilityRequestField(key) {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
				"reason": "unsupported capability_request field",
				"field":  key,
			})
		}
	}
	out := &CapabilityRequest{}
	if raw, present := obj["process_control"]; present {
		if reject := parseTrueOrEmpty(raw, "process_control", &out.ProcessControl); reject != nil {
			return nil, reject
		}
	}
	if raw, present := obj["host_execution"]; present {
		if reject := parseTrueOrEmpty(raw, "host_execution", &out.HostExecution); reject != nil {
			return nil, reject
		}
	}
	if raw, present := obj["credential_store"]; present {
		value, ok := raw.(bool)
		if !ok || !value {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{"capability": "credential_store", "reason": "credential_store must be true"})
		}
		out.CredentialStore = true
	}
	if out.HostExecution && BoolArg(args, "socks_proxy") {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{"reason": "host_execution does not use the mediated proxy"})
	}

	if resourcesRaw, ok := obj["host_resources"]; ok {
		ids, reject := parseHostResourceIDs(resourcesRaw)
		if reject != nil {
			return nil, reject
		}
		out.HostResources = ids
	}
	if pathsRaw, ok := obj["socket_paths"]; ok {
		paths, reject := parseSocketPaths(pathsRaw)
		if reject != nil {
			return nil, reject
		}
		out.SocketPaths = paths
	}
	if directRaw, ok := obj["direct_ip"]; ok {
		direct, reject := parseDirectIP(directRaw)
		if reject != nil {
			return nil, reject
		}
		out.DirectIP = direct
	}
	if listenRaw, ok := obj["local_listen"]; ok {
		listen, reject := parseLocalListen(listenRaw)
		if reject != nil {
			return nil, reject
		}
		out.LocalListen = listen
	}
	if connectRaw, ok := obj["loopback_connect"]; ok {
		connect, reject := parseLoopbackConnect(connectRaw)
		if reject != nil {
			return nil, reject
		}
		out.LoopbackConnect = connect
	}
	if rootRaw, ok := obj["write_root"]; ok {
		roots, directories, reject := parsePathSet(rootRaw, "write_root", MaxWriteRoots, "write_root must name between one and 32 absolute paths")
		if reject != nil {
			return nil, reject
		}
		out.WriteRoots = roots
		out.DirectoryWriteRoots = directories
	}
	if pathRaw, ok := obj["read_path"]; ok {
		paths, _, reject := parsePathSet(pathRaw, "read_path", MaxReadPaths, "read_path must name between one and 32 exact protected paths")
		if reject != nil {
			return nil, reject
		}
		out.ReadPaths = paths
	}
	if !out.ProcessControl && !out.CredentialStore && !out.HostExecution && len(out.HostResources) == 0 && len(out.SocketPaths) == 0 && out.DirectIP == nil && out.LocalListen == nil && out.LoopbackConnect == nil && len(out.WriteRoots) == 0 && len(out.ReadPaths) == 0 {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": "capability_request requires at least one declared capability",
		})
	}
	if out.HostExecution {
		// Host execution replaces every sandbox capability; the others are checked
		// for shape above but carry no authority.
		return &CapabilityRequest{HostExecution: true}, nil
	}
	return out, nil
}

// CanonicalArguments reduces a host_execution request to itself, so every
// reader of the arguments sees the request that takes effect. Arguments that
// do not parse are left for the parser to refuse.
func CanonicalArguments(args map[string]any) map[string]any {
	obj, _ := args["capability_request"].(map[string]any)
	if len(obj) < 2 {
		return args
	}
	request, reject := ParseCapabilityRequest(args)
	if reject != nil || request == nil || !request.HostExecution {
		return args
	}
	out := make(map[string]any, len(args))
	for key, value := range args {
		out[key] = value
	}
	out["capability_request"] = map[string]any{"host_execution": true}
	return out
}

func parsePathSet(raw any, capability string, limit int, limitError string) ([]string, []string, *toolrejection.ToolReject) {
	values, isList := raw.([]any)
	if !isList {
		values = []any{raw}
	}
	if len(values) == 0 || len(values) > limit {
		return nil, nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": limitError, "capability": capability,
		})
	}
	paths := make([]string, 0, len(values))
	var directories []string
	for _, value := range values {
		path, reject := parseCapabilityPath(value, capability)
		if reject != nil {
			return nil, nil, reject
		}
		if strings.HasSuffix(strings.TrimSpace(value.(string)), "/") && !slices.Contains(directories, path) {
			directories = append(directories, path)
		}
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	slices.Sort(directories)
	return paths, directories, nil
}

// parseCapabilityPath validates syntax; authority requires the invocation scratch root.
func parseCapabilityPath(raw any, capability string) (string, *toolrejection.ToolReject) {
	path, ok := raw.(string)
	path = filepath.Clean(strings.TrimSpace(path))
	if !ok || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) || !utf8.ValidString(path) || len(path) > 1024 {
		return "", toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": capability + " must be one absolute path of at most 1024 bytes", "capability": capability,
		})
	}
	return path, nil
}

// parseLoopbackConnect accepts {} (any local port) or {ports: [8000, …]}.
func parseLoopbackConnect(raw any) (*LoopbackConnectRequest, *toolrejection.ToolReject) {
	ports, reject := parsePortCapability(raw, "loopback_connect", MaxLoopbackConnectPorts, isolation.CodeLoopbackConnectRequestInvalid)
	if reject != nil {
		return nil, reject
	}
	return &LoopbackConnectRequest{Ports: ports}, nil
}

// parseLocalListen accepts {} (any local port) or {ports: [8000, …]}.
func parseLocalListen(raw any) (*LocalListenRequest, *toolrejection.ToolReject) {
	ports, reject := parsePortCapability(raw, "local_listen", MaxLocalListenPorts, isolation.CodeLocalListenRequestInvalid)
	if reject != nil {
		return nil, reject
	}
	return &LocalListenRequest{Ports: ports}, nil
}

func parsePortCapability(raw any, name string, limit int, code string) ([]uint16, *toolrejection.ToolReject) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, toolrejection.RejectInvalidArguments(code, map[string]any{
			"reason": name + " must be an object",
		})
	}
	for key := range obj {
		if key != "ports" {
			return nil, toolrejection.RejectInvalidArguments(code, map[string]any{
				"reason": "unsupported " + name + " field",
				"field":  key,
			})
		}
	}
	portsRaw, ok := obj["ports"]
	if !ok || portsRaw == nil {
		return nil, nil
	}
	list, ok := portsRaw.([]any)
	if !ok || len(list) == 0 || len(list) > limit {
		return nil, toolrejection.RejectInvalidArguments(code, map[string]any{
			"reason": "ports must be an array of 1 to 8 port numbers",
		})
	}
	seen := map[uint16]struct{}{}
	out := make([]uint16, 0, len(list))
	for _, v := range list {
		port, ok := capabilityPort(v)
		if !ok {
			return nil, toolrejection.RejectInvalidArguments(code, map[string]any{
				"reason": "each port must be an integer between 1 and 65535",
			})
		}
		portNumber := uint16(port) //nolint:gosec // Range checked above.
		if _, dup := seen[portNumber]; dup {
			continue
		}
		seen[portNumber] = struct{}{}
		out = append(out, portNumber)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func capabilityPort(raw any) (int, bool) {
	var port int
	switch value := raw.(type) {
	case int:
		port = value
	case int64:
		port = int(value)
		if int64(port) != value {
			return 0, false
		}
	case float64:
		port = int(value)
		if float64(port) != value {
			return 0, false
		}
	default:
		return 0, false
	}
	return port, port >= 1 && port <= 65535
}

func parseHostResourceIDs(raw any) ([]string, *toolrejection.ToolReject) {
	values, err := StringList(raw)
	if err != nil || len(values) == 0 || len(values) > hostresources.RequirementsMax {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": "host_resources must contain 1 to 16 ids",
		})
	}
	ids, parseErr := hostresources.ParseRequirements(strings.Join(values, ","))
	if parseErr != nil {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{
			"reason": parseErr.Error(),
		})
	}
	return ids, nil
}

func parseSocketPaths(pathsRaw any) ([]string, *toolrejection.ToolReject) {
	paths, err := StringList(pathsRaw)
	if err != nil {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeSocketPathInvalid, map[string]any{
			"reason": "socket_paths must be an array of strings",
		})
	}
	if len(paths) == 0 {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeSocketPathInvalid, map[string]any{
			"reason": "socket_paths must contain 1 to 8 paths",
		})
	}
	if len(paths) > confine.MaxSocketGrants {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeSocketPathLimit, map[string]any{
			"limit": confine.MaxSocketGrants,
			"count": len(paths),
		})
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || strings.ContainsRune(p, 0) || !utf8.ValidString(p) {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeSocketPathInvalid, map[string]any{
				"reason": "socket path must be non-empty valid UTF-8 without NUL",
				"path":   p,
			})
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeSocketPathInvalid, map[string]any{
			"reason": "socket_paths must contain 1 to 8 paths",
		})
	}
	return out, nil
}

func parseDirectIP(raw any) (*DirectIPRequest, *toolrejection.ToolReject) {
	switch v := raw.(type) {
	case bool:
		if !v {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
				"reason": "direct_ip: false is not a request — omit the field",
			})
		}
		return &DirectIPRequest{}, nil
	case []any:
		return parseDirectIPObject(map[string]any{"declared_destinations": v})
	case []string:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = item
		}
		return parseDirectIPObject(map[string]any{"declared_destinations": items})
	case map[string]any:
		return parseDirectIPObject(v)
	default:
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
			"reason": "direct_ip must be true, a destination list, or an object",
		})
	}
}

func parseDirectIPObject(obj map[string]any) (*DirectIPRequest, *toolrejection.ToolReject) {
	for key := range obj {
		if key != "declared_destinations" {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
				"reason": "unsupported direct_ip field",
				"field":  key,
			})
		}
	}
	req := &DirectIPRequest{}
	destRaw, ok := obj["declared_destinations"]
	if !ok || destRaw == nil {
		return req, nil
	}
	dests, err := StringList(destRaw)
	if err != nil {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
			"reason": "declared_destinations must be an array of strings",
		})
	}
	if len(dests) > MaxDirectIPDeclaredDestinations {
		return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
			"reason": "declared_destinations exceeds max",
			"limit":  MaxDirectIPDeclaredDestinations,
			"count":  len(dests),
		})
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(dests))
	for _, d := range dests {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if !utf8.ValidString(d) || hasNULOrControl(d) {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
				"reason": "declared destination must be valid UTF-8 without NUL or control characters",
			})
		}
		if utf8.RuneCountInString(d) == 0 {
			continue
		}
		if len(d) > MaxDirectIPDeclaredBytes {
			return nil, toolrejection.RejectInvalidArguments(isolation.CodeDirectIPRequestInvalid, map[string]any{
				"reason": "declared destination exceeds max byte length",
				"limit":  MaxDirectIPDeclaredBytes,
			})
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	sort.Strings(out)
	req.DeclaredDestinations = out
	return req, nil
}

func hasNULOrControl(s string) bool {
	for _, r := range s {
		if r == 0 || r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func StringList(v any) ([]string, error) {
	switch t := v.(type) {
	case []string:
		return append([]string(nil), t...), nil
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, ok := item.(string)
			if !ok {
				return nil, errNotStringList
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, errNotStringList
	}
}

var errNotStringList = ErrString("not a string list")

type ErrString string

func (e ErrString) Error() string { return string(e) }

// ParseSocksProxyArg validates the top-level proxy-environment switch.
func ParseSocksProxyArg(args map[string]any) (bool, *toolrejection.ToolReject) {
	if args == nil {
		return false, nil
	}
	raw, ok := args["socks_proxy"]
	if !ok || raw == nil {
		return false, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return false, toolrejection.RejectInvalidArguments(isolation.CodeSocksProxyInvalid, map[string]any{
			"reason": "socks_proxy must be a boolean",
		})
	}
	return b, nil
}

// ResolveCapabilitySockets resolves every requested path. Failures reject before spawn.
func ResolveCapabilitySockets(req *CapabilityRequest) ([]confine.SocketGrant, *toolrejection.ToolReject) {
	if req == nil || len(req.SocketPaths) == 0 {
		return nil, nil
	}
	out := make([]confine.SocketGrant, 0, len(req.SocketPaths))
	byResolved := map[string]confine.SocketGrant{}
	for _, path := range req.SocketPaths {
		g, err := confine.ResolveSocketRequest(path)
		if err != nil {
			return nil, SocketResolveReject(err)
		}
		if _, ok := byResolved[g.ResolvedPath]; ok {
			continue
		}
		byResolved[g.ResolvedPath] = g
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ResolvedPath == out[j].ResolvedPath {
			return out[i].ApprovedPath < out[j].ApprovedPath
		}
		return out[i].ResolvedPath < out[j].ResolvedPath
	})
	return out, nil
}

func parseTrueOrEmpty(raw any, name string, target *bool) *toolrejection.ToolReject {
	switch value := raw.(type) {
	case bool:
		*target = value
	case map[string]any:
		*target = len(value) == 0
	}
	if !*target {
		return toolrejection.RejectInvalidArguments(isolation.CodeCapabilityRequestInvalid, map[string]any{"capability": name, "reason": name + " must be true or an empty object"})
	}
	return nil
}

var socketResolveRejectCodes = map[wire.ApiErrorCode]string{
	confine.SocketResolveInvalid:   isolation.CodeSocketPathInvalid,
	confine.SocketResolveNotFound:  isolation.CodeSocketPathNotFound,
	confine.SocketResolveNotSocket: isolation.CodeSocketPathNotSocket,
	confine.SocketResolveRefused:   isolation.CodeSocketPathRefused,
	confine.SocketResolveLimit:     isolation.CodeSocketPathLimit,
	confine.SocketResolveChanged:   isolation.CodeSocketPathChanged,
}

func SocketResolveReject(err error) *toolrejection.ToolReject {
	var se *confine.SocketResolveError
	if errors.As(err, &se) && se != nil {
		code := isolation.CodeSocketPathRefused
		if se.Code.IsSocketResolution() {
			if mapped, ok := socketResolveRejectCodes[se.Code]; ok {
				code = mapped
			}
		}
		return toolrejection.RejectInvalidArguments(code, map[string]any{"path": se.Path, "reason": se.Error()})
	}
	return &toolrejection.ToolReject{Code: isolation.CodeSocketPathRefused, Data: map[string]any{
		"reason": err.Error(),
	}}
}
