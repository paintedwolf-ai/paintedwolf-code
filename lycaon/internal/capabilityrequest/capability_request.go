package capabilityrequest

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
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
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "capability_request must be an object",
		})
	}
	if len(obj) == 0 {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "capability_request must not be empty",
		})
	}
	for key := range obj {
		if !toolcontract.IsCapabilityRequestField(key) {
			return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
				"reason": "unsupported capability_request field",
				"field":  key,
			})
		}
	}
	out := &CapabilityRequest{}
	parser := &fieldParser{out: out}
	for _, field := range toolcontract.CapabilityRequestFieldTable[*toolrejection.ToolReject]() {
		if raw, present := obj[field.Field]; present {
			if reject := field.Parse(parser, raw); reject != nil {
				return nil, reject
			}
		}
	}
	if out.HostExecution && BoolArg(args, "socks_proxy") {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{"reason": "host_execution does not use the mediated proxy"})
	}
	if out.HostExecution {
		// Host execution replaces every sandbox capability; the others are checked
		// for shape above but carry no authority.
		return &CapabilityRequest{HostExecution: true}, nil
	}
	return out, nil
}

// fieldParser records each parsed capability_request field on out.
type fieldParser struct {
	out *CapabilityRequest
}

func (p *fieldParser) HostResources(raw any) *toolrejection.ToolReject {
	ids, reject := parseHostResourceIDs(raw)
	if reject != nil {
		return reject
	}
	p.out.HostResources = ids
	return nil
}

func (p *fieldParser) SocketPaths(raw any) *toolrejection.ToolReject {
	paths, reject := parseSocketPaths(raw)
	if reject != nil {
		return reject
	}
	p.out.SocketPaths = paths
	return nil
}

func (p *fieldParser) ProcessControl(raw any) *toolrejection.ToolReject {
	return parseTrueOrEmpty(raw, "process_control", &p.out.ProcessControl)
}

func (p *fieldParser) HostExecution(raw any) *toolrejection.ToolReject {
	return parseTrueOrEmpty(raw, "host_execution", &p.out.HostExecution)
}

func (p *fieldParser) CredentialStore(raw any) *toolrejection.ToolReject {
	if value, ok := raw.(bool); !ok || !value {
		return toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{"capability": "credential_store", "reason": "credential_store must be true"})
	}
	p.out.CredentialStore = true
	return nil
}

func (p *fieldParser) DirectIP(raw any) *toolrejection.ToolReject {
	direct, reject := parseDirectIP(raw)
	if reject != nil {
		return reject
	}
	p.out.DirectIP = direct
	return nil
}

func (p *fieldParser) LocalListen(raw any) *toolrejection.ToolReject {
	listen, reject := parseLocalListen(raw)
	if reject != nil {
		return reject
	}
	p.out.LocalListen = listen
	return nil
}

func (p *fieldParser) LoopbackConnect(raw any) *toolrejection.ToolReject {
	connect, reject := parseLoopbackConnect(raw)
	if reject != nil {
		return reject
	}
	p.out.LoopbackConnect = connect
	return nil
}

func (p *fieldParser) WriteRoot(raw any) *toolrejection.ToolReject {
	roots, directories, reject := parsePathSet(raw, "write_root", MaxWriteRoots, "write_root must name between one and 32 paths")
	if reject != nil {
		return reject
	}
	p.out.WriteRoots = roots
	p.out.DirectoryWriteRoots = directories
	return nil
}

func (p *fieldParser) ReadPath(raw any) *toolrejection.ToolReject {
	paths, _, reject := parsePathSet(raw, "read_path", MaxReadPaths, "read_path must name between one and 32 exact protected paths")
	if reject != nil {
		return reject
	}
	p.out.ReadPaths = paths
	return nil
}

// parseTrueOrEmpty accepts true or an empty object.
func parseTrueOrEmpty(raw any, name string, target *bool) *toolrejection.ToolReject {
	switch value := raw.(type) {
	case bool:
		*target = value
	case map[string]any:
		*target = len(value) == 0
	}
	if !*target {
		return toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{"capability": name, "reason": name + " must be true or an empty object"})
	}
	return nil
}

// pathFields are the request fields whose values name places on this machine.
var pathFields = []string{"socket_paths", "write_root", "read_path"}

// CanonicalArguments gives every reader of the arguments the request that takes
// effect: place makes each path absolute, and a host_execution request is
// reduced to itself. What does not parse is left for the parser to refuse.
func CanonicalArguments(args map[string]any, place func(entry string) (string, bool)) map[string]any {
	obj, _ := args["capability_request"].(map[string]any)
	if len(obj) == 0 {
		return args
	}
	request := maps.Clone(obj)
	for _, field := range pathFields {
		if value, present := obj[field]; present {
			request[field] = placed(value, place)
		}
	}
	out := maps.Clone(args)
	out["capability_request"] = request
	if len(request) > 1 {
		if parsed, reject := ParseCapabilityRequest(out); reject == nil && parsed != nil && parsed.HostExecution {
			out["capability_request"] = map[string]any{"host_execution": true}
		}
	}
	return out
}

// placed makes the paths of one field absolute, keeping its shape and the
// trailing slash that marks a folder.
func placed(value any, place func(string) (string, bool)) any {
	switch value := value.(type) {
	case string:
		entry := strings.TrimSpace(value)
		if entry == "" || filepath.IsAbs(entry) || strings.ContainsRune(entry, 0) {
			return value
		}
		path, ok := place(entry)
		if !ok {
			return value
		}
		if strings.HasSuffix(entry, "/") && !strings.HasSuffix(path, "/") {
			path += "/"
		}
		return path
	case []any:
		out := make([]any, len(value))
		for i, entry := range value {
			out[i] = placed(entry, place)
		}
		return out
	}
	return value
}

func parsePathSet(raw any, capability string, limit int, limitError string) ([]string, []string, *toolrejection.ToolReject) {
	values, isList := raw.([]any)
	if !isList {
		values = []any{raw}
	}
	if len(values) == 0 || len(values) > limit {
		return nil, nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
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

// maxCapabilityPathBytes bounds one path of a capability request.
const maxCapabilityPathBytes = 1024

// pathProblem says why an entry cannot be read as a path, or is empty.
func pathProblem(raw any) string {
	entry, text := raw.(string)
	path := filepath.Clean(strings.TrimSpace(entry))
	switch {
	case !text:
		return "not_text"
	case strings.TrimSpace(entry) == "":
		return "empty"
	case strings.ContainsRune(entry, 0) || !utf8.ValidString(entry):
		return "characters"
	case len(path) > maxCapabilityPathBytes:
		return "too_long"
	case !filepath.IsAbs(path):
		// A start that is still relative stood for no folder; a shell may open another.
		entry = strings.TrimSpace(entry)
		if _, _, session := projectroot.SessionAddress(entry); session {
			return "no_session_folder"
		}
		if projectroot.StartsWithExpansion(entry) {
			return "unknown_name"
		}
		return "no_folder"
	}
	return ""
}

var pathProblemFlags = map[string]string{
	"not_text":          "path_not_text",
	"empty":             "path_empty",
	"characters":        "path_characters",
	"unknown_name":      "path_unknown_name",
	"no_session_folder": "path_no_session_folder",
	"no_folder":         "path_without_folder",
}

// pathProblemFacts name the field, the entry and what is wrong with it.
func pathProblemFacts(field string, raw any, problem string) map[string]any {
	data := map[string]any{"field": "capability_request." + field, "path_problem": problem}
	if flag := pathProblemFlags[problem]; flag != "" {
		data[flag] = true
	}
	if problem == "too_long" {
		data["limit"] = maxCapabilityPathBytes
	}
	if problem != "not_text" && problem != "empty" && problem != "too_long" {
		data["requested_path"] = strings.ToValidUTF8(strings.ReplaceAll(raw.(string), "\x00", `\0`), "?")
	}
	return data
}

// parseCapabilityPath validates syntax; authority requires the invocation scratch root.
func parseCapabilityPath(raw any, capability string) (string, *toolrejection.ToolReject) {
	if problem := pathProblem(raw); problem != "" {
		data := pathProblemFacts(capability, raw, problem)
		data["capability"] = capability
		return "", toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, data)
	}
	return filepath.Clean(strings.TrimSpace(raw.(string))), nil
}

// parseLoopbackConnect accepts {} (any local port) or {ports: [8000, …]}.
func parseLoopbackConnect(raw any) (*LoopbackConnectRequest, *toolrejection.ToolReject) {
	ports, reject := parsePortCapability(raw, "loopback_connect", MaxLoopbackConnectPorts, policycode.SandboxLoopbackConnectRequestInvalid)
	if reject != nil {
		return nil, reject
	}
	return &LoopbackConnectRequest{Ports: ports}, nil
}

// parseLocalListen accepts {} (any local port) or {ports: [8000, …]}.
func parseLocalListen(raw any) (*LocalListenRequest, *toolrejection.ToolReject) {
	ports, reject := parsePortCapability(raw, "local_listen", MaxLocalListenPorts, policycode.SandboxLocalListenRequestInvalid)
	if reject != nil {
		return nil, reject
	}
	return &LocalListenRequest{Ports: ports}, nil
}

func parsePortCapability(raw any, name string, limit int, code policycode.Code) ([]uint16, *toolrejection.ToolReject) {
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
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "host_resources must contain 1 to 16 ids",
		})
	}
	ids, parseErr := hostresources.ParseRequirements(strings.Join(values, ","))
	if parseErr != nil {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": parseErr.Error(),
		})
	}
	if len(ids) == 0 {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxCapabilityRequestInvalid, map[string]any{
			"reason": "host_resources must contain 1 to 16 ids",
		})
	}
	return ids, nil
}

func parseSocketPath(raw any) (string, *toolrejection.ToolReject) {
	if problem := pathProblem(raw); problem != "" {
		return "", toolrejection.RejectInvalidArguments(policycode.SandboxSocketPathInvalid, pathProblemFacts("socket_paths", raw, problem))
	}
	return strings.TrimSpace(raw.(string)), nil
}

func parseSocketPaths(pathsRaw any) ([]string, *toolrejection.ToolReject) {
	paths, err := StringList(pathsRaw)
	if err != nil {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxSocketPathInvalid, map[string]any{
			"reason": "socket_paths must be an array of strings",
		})
	}
	if len(paths) == 0 {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxSocketPathInvalid, map[string]any{
			"reason": "socket_paths must contain 1 to 8 paths",
		})
	}
	if len(paths) > confine.MaxSocketGrants {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxSocketPathLimit, map[string]any{
			"limit": confine.MaxSocketGrants,
			"count": len(paths),
		})
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p, reject := parseSocketPath(p)
		if reject != nil {
			return nil, reject
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func parseDirectIP(raw any) (*DirectIPRequest, *toolrejection.ToolReject) {
	switch v := raw.(type) {
	case bool:
		if !v {
			return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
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
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
			"reason": "direct_ip must be true, a destination list, or an object",
		})
	}
}

func parseDirectIPObject(obj map[string]any) (*DirectIPRequest, *toolrejection.ToolReject) {
	for key := range obj {
		if key != "declared_destinations" {
			return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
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
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
			"reason": "declared_destinations must be an array of strings",
		})
	}
	if len(dests) > MaxDirectIPDeclaredDestinations {
		return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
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
			return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
				"reason": "declared destination must be valid UTF-8 without NUL or control characters",
			})
		}
		if utf8.RuneCountInString(d) == 0 {
			continue
		}
		if len(d) > MaxDirectIPDeclaredBytes {
			return nil, toolrejection.RejectInvalidArguments(policycode.SandboxDirectIpRequestInvalid, map[string]any{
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
		return false, toolrejection.RejectInvalidArguments(policycode.SandboxSocksProxyInvalid, map[string]any{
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
			return nil, SocketPathReject(path, err)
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

// SocketPathReject refuses the socket requested at path. A resolution error
// classifies the refusal; any other failure refuses that path.
func SocketPathReject(path string, err error) *toolrejection.ToolReject {
	var se *confine.SocketResolveError
	if !errors.As(err, &se) || se == nil {
		se = &confine.SocketResolveError{Code: confine.SocketResolveRefused, Path: path, Err: err}
	}
	return SocketResolveReject(se)
}

var socketResolveRejectCodes = map[wire.ApiErrorCode]policycode.Code{
	confine.SocketResolveInvalid:   policycode.SandboxSocketPathInvalid,
	confine.SocketResolveNotFound:  policycode.SandboxSocketPathNotFound,
	confine.SocketResolveNotSocket: policycode.SandboxSocketPathNotSocket,
	confine.SocketResolveRefused:   policycode.SandboxSocketPathRefused,
	confine.SocketResolveLimit:     policycode.SandboxSocketPathLimit,
	confine.SocketResolveChanged:   policycode.SandboxSocketPathChanged,
}

// SocketResolveReject maps a socket resolution failure to its refusal.
func SocketResolveReject(err error) *toolrejection.ToolReject {
	var se *confine.SocketResolveError
	if resolved := errors.As(err, &se); !resolved || se == nil {
		var data map[string]any
		if !resolved && err != nil {
			data = map[string]any{"reason": err.Error()}
		}
		return toolrejection.RejectInvalidArguments(policycode.SandboxSocketPathRefused, data)
	}
	code, ok := socketResolveRejectCodes[se.Code]
	if !ok {
		code = policycode.SandboxSocketPathRefused
	}
	return toolrejection.RejectInvalidArguments(code, map[string]any{"path": se.Path, "reason": se.Error()})
}
