package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/pkg/api"
)

// isContainerForwarderProcess reports whether procName is a known container engine
// port-forwarding process.
func isContainerForwarderProcess(procName string) bool {
	base := strings.ToLower(strings.TrimSpace(filepath.Base(procName)))
	switch base {
	case "docker-proxy", "dockerd",
		"com.docker.backend", "com.docker.backe",
		"com.docker.vpnkit", "com.docker.vpnki", "vpnkit-bridge",
		"gvproxy", "vfkit",
		"orbstack", "orbstack helper",
		"limactl", "colima",
		"podman", "rootlessport", "slirp4netns", "pasta", "conmon":
		return true
	default:
		return false
	}
}

// DescribePortHolders formats a human-readable summary of all holders on port,
// including container publication mismatches when present.
func DescribePortHolders(port uint16, holders []LoopbackHolder, pub *ContainerPortPublication) string {
	if len(holders) == 0 {
		if pub != nil && pub.ContainerName != "" {
			return fmt.Sprintf("Container %s in this chat publishes port %d, but no host process is listening on it.", pub.ContainerName, port)
		}
		return fmt.Sprintf("Port %d has no active listener.", port)
	}
	multi := len(holders) > 1
	parts := make([]string, 0, len(holders)+1)
	hasContainerHolder := false
	for _, h := range holders {
		if h.Kind == api.LoopbackHolderKindContainerForwarder {
			hasContainerHolder = true
		}
		parts = append(parts, describeSingleHolder(port, h, multi))
	}
	if pub != nil && pub.ContainerName != "" && !hasContainerHolder {
		family := ""
		switch {
		case pub.IPv4 && !pub.IPv6:
			family = " on IPv4 (127.0.0.1)"
		case pub.IPv6 && !pub.IPv4:
			family = " on IPv6 ([::1])"
		}
		parts = append(parts, fmt.Sprintf("Container %s in this chat publishes port %d%s.", pub.ContainerName, port, family))
	}
	return strings.Join(parts, " ")
}

func describeSingleHolder(port uint16, h LoopbackHolder, includeAddr bool) string {
	loc := fmt.Sprintf("Port %d", port)
	if includeAddr && h.Addr.IsValid() {
		loc = fmt.Sprintf("Port %d (%s)", port, h.Addr.Addr())
	}
	switch h.Kind {
	case api.LoopbackHolderKindOtherSession:
		cmdPart := "a process"
		if h.Command != "" {
			cmdPart = "`" + h.Command + "`"
		} else if h.ProcessName != "" {
			cmdPart = "`" + h.ProcessName + "`"
		}
		rolePart := ""
		if h.Background {
			if h.Handle != "" {
				rolePart = fmt.Sprintf(", a background command (%s)", h.Handle)
			} else {
				rolePart = ", a background command"
			}
		} else if h.Handle != "" {
			rolePart = fmt.Sprintf(" (%s)", h.Handle)
		}
		chatPart := " in another chat"
		if h.SessionTitle != "" {
			chatPart = fmt.Sprintf(" in the chat '%s'", h.SessionTitle)
		} else if h.SessionID != "" {
			chatPart = fmt.Sprintf(" in chat %s", h.SessionID)
		}
		projPart := ""
		if h.ProjectName != "" {
			projPart = fmt.Sprintf(" in the project '%s'", h.ProjectName)
		} else if h.ProjectID != "" {
			projPart = fmt.Sprintf(" in project %s", h.ProjectID)
		}
		return fmt.Sprintf("%s is served by %s%s%s%s.", loc, cmdPart, rolePart, chatPart, projPart)
	case api.LoopbackHolderKindExternalProcess:
		if h.ProcessName != "" && h.PID > 0 {
			return fmt.Sprintf("%s is held by external process `%s` (PID %d) running outside Painted Wolf Code.", loc, h.ProcessName, h.PID)
		}
		if h.PID > 0 {
			return fmt.Sprintf("%s is held by external process PID %d running outside Painted Wolf Code.", loc, h.PID)
		}
		return fmt.Sprintf("%s is held by an external process running outside Painted Wolf Code.", loc)
	case api.LoopbackHolderKindUnknown:
		return fmt.Sprintf("%s is held by an uninspectable host process.", loc)
	case api.LoopbackHolderKindContainerForwarder:
		if h.ContainerName != "" {
			return fmt.Sprintf("%s is forwarded for container %s in this chat.", loc, h.ContainerName)
		}
		return fmt.Sprintf("%s is forwarded for a container in this chat.", loc)
	case api.LoopbackHolderKindThisSession:
		if h.Command != "" {
			return fmt.Sprintf("%s is served by `%s` in this chat.", loc, h.Command)
		}
		return fmt.Sprintf("%s is served by process %d in this chat.", loc, h.PID)
	default:
		return fmt.Sprintf("%s has an unverified listener.", loc)
	}
}

// podmanMachineDiscovery is what Podman's machine inspection contributed.
type podmanMachineDiscovery string

const (
	// podmanMachineUndeclared: no machine connection is declared, so
	// nothing was inspected.
	podmanMachineUndeclared podmanMachineDiscovery = "undeclared"
	// podmanMachineFound: inspection reported a host API socket.
	podmanMachineFound podmanMachineDiscovery = "found"
	// podmanMachineNoSocket: inspection succeeded and reported none.
	podmanMachineNoSocket podmanMachineDiscovery = "no_socket"
	// podmanMachineUnavailable: inspection failed or timed out, so this
	// source found no socket.
	podmanMachineUnavailable podmanMachineDiscovery = "unavailable"
)

// containerEngineDiscovery is the engine sockets found at engine start and
// how the Podman machine source fared.
type containerEngineDiscovery struct {
	sockets       []string
	podmanMachine podmanMachineDiscovery
}

// podmanMachineInspector reports `podman machine inspect` JSON for Podman's
// default machine.
type podmanMachineInspector func(ctx context.Context) ([]byte, error)

// discoverContainerEngines returns the container engine sockets the Docker
// and Podman clients reach: the endpoints their environment names, every
// registered Docker context (Docker Desktop, Colima, OrbStack and Rancher
// Desktop each register one), every local Podman connection, the host socket
// of a declared Podman machine, and each client's default service socket.
func discoverContainerEngines(ctx context.Context) containerEngineDiscovery {
	return containerEngines(ctx, os.Getenv, os.Getuid(), inspectPodmanMachine)
}

func inspectPodmanMachine(ctx context.Context) ([]byte, error) {
	stdout, _, code, err := exec.RunSeparate(ctx, "podman", []string{"machine", "inspect"}, exec.ExecOpts{
		Launch:         exec.HostLaunch("podman_machine_inspect"),
		Timeout:        hostresources.SnapshotTimeout,
		MaxOutputBytes: exec.DefaultMaxOutputBytes,
	})
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("podman machine inspect exited %d", code)
	}
	return stdout, nil
}

// podmanMachineSockets reads each inspected machine's host API socket.
func podmanMachineSockets(ctx context.Context, inspect podmanMachineInspector) ([]string, podmanMachineDiscovery) {
	out, err := inspect(ctx)
	if err != nil {
		return nil, podmanMachineUnavailable
	}
	var machines []struct {
		ConnectionInfo struct {
			PodmanSocket *struct{ Path string }
		}
	}
	if json.Unmarshal(out, &machines) != nil {
		return nil, podmanMachineUnavailable
	}
	var sockets []string
	for _, machine := range machines {
		if socket := machine.ConnectionInfo.PodmanSocket; socket != nil && socket.Path != "" {
			sockets = append(sockets, socket.Path)
		}
	}
	if len(sockets) == 0 {
		return nil, podmanMachineNoSocket
	}
	return sockets, podmanMachineFound
}

func containerEngines(ctx context.Context, getenv func(string) string, uid int, inspect podmanMachineInspector) containerEngineDiscovery {
	var sockets []string
	seen := make(map[string]bool)
	addSocket := func(sock string) {
		sock = strings.TrimPrefix(sock, "unix://")
		if sock != "" && !seen[sock] {
			seen[sock] = true
			sockets = append(sockets, sock)
		}
	}
	addSocket(getenv("DOCKER_HOST"))
	addSocket(getenv("CONTAINER_HOST"))
	if home := getenv("HOME"); home != "" {
		for _, sock := range dockerContextSockets(home) {
			addSocket(sock)
		}
	}
	podmanSockets, machineDeclared := podmanConnectionSockets(getenv, uid)
	for _, sock := range podmanSockets {
		addSocket(sock)
	}
	machine := podmanMachineUndeclared
	if machineDeclared {
		var machineSockets []string
		machineSockets, machine = podmanMachineSockets(ctx, inspect)
		for _, sock := range machineSockets {
			addSocket(sock)
		}
	}
	addSocket("/var/run/docker.sock")
	runtimeDir := getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", uid)
	}
	addSocket(filepath.Join(runtimeDir, "podman", "podman.sock"))
	addSocket("/run/podman/podman.sock")
	return containerEngineDiscovery{sockets: sockets, podmanMachine: machine}
}

// dockerContextSockets lists the Docker endpoint of every registered context,
// the current context first.
func dockerContextSockets(homeDir string) []string {
	metaDir := filepath.Join(homeDir, ".docker", "contexts", "meta")
	var sockets []string
	if current := currentDockerContext(homeDir); current != "" {
		// Docker names a context's metadata directory by the digest of its name.
		sum := sha256.Sum256([]byte(current))
		if sock := readSocketFromMetaJSON(filepath.Join(metaDir, hex.EncodeToString(sum[:]), "meta.json")); sock != "" {
			sockets = append(sockets, sock)
		}
	}
	entries, err := os.ReadDir(metaDir)
	if err != nil {
		return sockets
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if sock := readSocketFromMetaJSON(filepath.Join(metaDir, e.Name(), "meta.json")); sock != "" {
			sockets = append(sockets, sock)
		}
	}
	return sockets
}

// containersSystemConf lists Podman's system configuration files, lowest
// precedence first; an account's own file follows them.
var containersSystemConf = []string{"/usr/share/containers/containers.conf", "/etc/containers/containers.conf"}

// podmanConnectionSockets lists the unix endpoints of Podman's declared
// connections, the default first, and whether any connection is a Podman
// machine. The connections file overrides containers.conf destinations of the
// same name. A machine connection reaches its guest's socket over SSH, which
// names no socket on this host.
func podmanConnectionSockets(getenv func(string) string, uid int) ([]string, bool) {
	configDir := podmanConfigDir(getenv, uid)
	uris, machines, preferred := containersConfDestinations(getenv, uid, configDir)
	connectionsFile := getenv("PODMAN_CONNECTIONS_CONF")
	if connectionsFile == "" && configDir != "" {
		connectionsFile = filepath.Join(configDir, "podman-connections.json")
	}
	if fileDefault := readPodmanConnections(connectionsFile, uris, machines); fileDefault != "" {
		preferred = fileDefault
	}
	names := slices.Sorted(maps.Keys(uris))
	if i := slices.Index(names, preferred); i > 0 {
		names = slices.Insert(slices.Delete(names, i, i+1), 0, preferred)
	}
	var sockets []string
	for _, name := range names {
		if sock, local := strings.CutPrefix(uris[name], "unix://"); local && sock != "" {
			sockets = append(sockets, sock)
		}
	}
	return sockets, slices.Contains(slices.Collect(maps.Values(machines)), true)
}

// podmanConfigDir is where Podman keeps the account's configuration: the
// system directory for root, the account's configuration home otherwise.
func podmanConfigDir(getenv func(string) string, uid int) string {
	if uid == 0 {
		return "/etc/containers"
	}
	home := getenv("XDG_CONFIG_HOME")
	if home == "" && getenv("HOME") != "" {
		home = filepath.Join(getenv("HOME"), ".config")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, "containers")
}

// containersConfDestinations reads service destinations, which of them are
// machines, and the active one from containers.conf: CONTAINERS_CONF alone
// when set, otherwise the system files and then the account's.
func containersConfDestinations(getenv func(string) string, uid int, configDir string) (map[string]string, map[string]bool, string) {
	files := []string{getenv("CONTAINERS_CONF")}
	if files[0] == "" {
		files = slices.Clone(containersSystemConf)
		if uid != 0 && configDir != "" {
			files = append(files, filepath.Join(configDir, "containers.conf"))
		}
	}
	uris := map[string]string{}
	machines := map[string]bool{}
	var active string
	for _, path := range files {
		var conf struct {
			Engine struct {
				ActiveService       string `toml:"active_service"`
				ServiceDestinations map[string]struct {
					URI       string `toml:"uri"`
					IsMachine bool   `toml:"is_machine"`
				} `toml:"service_destinations"`
			} `toml:"engine"`
		}
		if _, err := toml.DecodeFile(filepath.Clean(path), &conf); err != nil {
			continue
		}
		if conf.Engine.ActiveService != "" {
			active = conf.Engine.ActiveService
		}
		for name, destination := range conf.Engine.ServiceDestinations {
			uris[name] = destination.URI
			machines[name] = destination.IsMachine
		}
	}
	return uris, machines, active
}

// readPodmanConnections merges the connections file's URIs and machine marks
// into uris and machines and returns its default connection.
func readPodmanConnections(path string, uris map[string]string, machines map[string]bool) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- Podman's connections file
	if err != nil {
		return ""
	}
	var file struct {
		Connection struct {
			Default     string
			Connections map[string]struct {
				URI       string
				IsMachine bool
			}
		}
	}
	if json.Unmarshal(data, &file) != nil {
		return ""
	}
	for name, destination := range file.Connection.Connections {
		uris[name] = destination.URI
		machines[name] = destination.IsMachine
	}
	return file.Connection.Default
}

func currentDockerContext(homeDir string) string {
	configData, err := os.ReadFile(filepath.Join(homeDir, ".docker", "config.json")) // #nosec G304 G703 -- fixed user docker config path
	if err != nil {
		return ""
	}
	var cfg struct {
		CurrentContext string `json:"currentContext"`
	}
	if err := json.Unmarshal(configData, &cfg); err != nil {
		return ""
	}
	return cfg.CurrentContext
}

func readSocketFromMetaJSON(metaFile string) string {
	data, err := os.ReadFile(filepath.Clean(metaFile)) // #nosec G304 G703 -- context metadata file path
	if err != nil {
		return ""
	}
	var meta struct {
		Endpoints struct {
			Docker struct {
				Host string `json:"Host"`
			} `json:"docker"`
		} `json:"Endpoints"`
	}
	if err := json.Unmarshal(data, &meta); err == nil && meta.Endpoints.Docker.Host != "" {
		return strings.TrimPrefix(meta.Endpoints.Docker.Host, "unix://")
	}
	return ""
}

type dockerContainerInfo struct {
	ID         string
	Name       string
	WorkingDir string
	Ports      []containerPortMapping
}

type containerPortMapping struct {
	IP           string
	PublicPort   uint16
	LoopbackOnly bool
}

// findContainerPublishedPort matches a workspace container publishing port. It
// is loopback-only when every publication of that port is.
func (p *DefaultLoopbackProvenance) findContainerPublishedPort(ctx context.Context, workspaceDir string, port uint16) (ContainerPortPublication, bool) {
	if p.containers == nil {
		return ContainerPortPublication{}, false
	}
	canonWorkspace := ""
	if workspaceDir != "" {
		if c, err := filepath.EvalSymlinks(workspaceDir); err == nil {
			canonWorkspace = c
		} else {
			canonWorkspace = workspaceDir
		}
	}
	match, found := ContainerPortPublication{LoopbackOnly: true}, false
	for _, c := range p.containers(ctx) {
		if canonWorkspace == "" || !composeProjectMatches(c.WorkingDir, canonWorkspace, workspaceDir) {
			continue
		}
		for _, pub := range c.Ports {
			if pub.PublicPort != port {
				continue
			}
			if !found {
				match.ContainerID = c.ID
				match.ContainerName = c.Name
				match.HostIP = strings.TrimSpace(pub.IP)
				match.HostPort = pub.PublicPort
				found = true
			}
			match.LoopbackOnly = match.LoopbackOnly && pub.LoopbackOnly
			ip := strings.TrimSpace(pub.IP)
			if ip == "" {
				match.IPv4 = true
				match.IPv6 = true
			} else if addr, err := netip.ParseAddr(ip); err == nil {
				if addr.Unmap().Is4() {
					match.IPv4 = true
				} else {
					match.IPv6 = true
				}
			} else {
				match.IPv4 = true
				match.IPv6 = true
			}
		}
	}
	return match, found
}

func composeProjectMatches(containerDir, canonWorkspace, origWorkspace string) bool {
	if containerDir == "" {
		return false
	}
	if containerDir == canonWorkspace || containerDir == origWorkspace {
		return true
	}
	canonContainer, err := filepath.EvalSymlinks(containerDir)
	return err == nil && (canonContainer == canonWorkspace || canonContainer == origWorkspace)
}

// queryDockerContainers lists containers from every reachable engine socket.
func queryDockerContainers(ctx context.Context, sockets []string) []dockerContainerInfo {
	var out []dockerContainerInfo
	for _, sock := range sockets {
		if _, err := os.Stat(sock); err != nil {
			continue
		}
		containers, err := queryDockerContainersOverSocket(ctx, sock)
		if err == nil {
			out = append(out, containers...)
		}
	}
	return out
}

func queryDockerContainersOverSocket(ctx context.Context, socketPath string) ([]dockerContainerInfo, error) {
	dial := descriptors.Process().Dial((&net.Dialer{}).DialContext)
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, "unix", socketPath)
		},
	}
	client := &http.Client{Transport: tr, Timeout: 500 * time.Millisecond}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v1.41/containers/json", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker API returned status %d", resp.StatusCode)
	}

	var raw []struct {
		ID    string   `json:"Id"`
		Names []string `json:"Names"`
		Ports []struct {
			IP         string `json:"IP"`
			PublicPort uint16 `json:"PublicPort"`
		} `json:"Ports"`
		Labels map[string]string `json:"Labels"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}

	out := make([]dockerContainerInfo, 0, len(raw))
	for _, c := range raw {
		name := ""
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		var mappings []containerPortMapping
		for _, port := range c.Ports {
			if port.PublicPort > 0 {
				mappings = append(mappings, containerPortMapping{
					IP:           port.IP,
					PublicPort:   port.PublicPort,
					LoopbackOnly: egress.LoopbackLiteral(port.IP),
				})
			}
		}
		out = append(out, dockerContainerInfo{
			ID:         c.ID,
			Name:       name,
			WorkingDir: c.Labels["com.docker.compose.project.working_dir"],
			Ports:      mappings,
		})
	}
	return out, nil
}

func applyPortHolderDetails(
	ctx context.Context,
	provenance LoopbackProvenanceResolver,
	invokingSessionID, projectDir string,
	ports []uint16,
	details map[string]any,
) string {
	if provenance == nil || len(ports) == 0 {
		return ""
	}
	var allHolders []LoopbackHolder
	var published *ContainerPortPublication
	var mismatch bool
	var descriptions []string
	for _, port := range ports {
		_, ev := provenance.IsSessionOwned(ctx, invokingSessionID, projectDir, port)
		if len(ev.Holders) > 0 {
			allHolders = append(allHolders, ev.Holders...)
		}
		if ev.ContainerMismatch {
			mismatch = true
		}
		if ev.PublishedContainer != nil && published == nil {
			cp := *ev.PublishedContainer
			published = &cp
		}
		if len(ev.Holders) > 0 || (ev.ContainerMismatch && ev.PublishedContainer != nil) {
			desc := DescribePortHolders(port, ev.Holders, ev.PublishedContainer)
			if desc == "" {
				desc = strings.TrimSpace(ev.Description)
			}
			if desc != "" && !slices.Contains(descriptions, desc) {
				descriptions = append(descriptions, desc)
			}
		}
	}
	if details != nil {
		if len(allHolders) > 0 {
			holderMaps := make([]map[string]any, 0, len(allHolders))
			for _, h := range allHolders {
				m := map[string]any{
					"kind": string(h.Kind),
				}
				if h.Addr.IsValid() {
					m["address"] = h.Addr.String()
				}
				if h.PID > 0 {
					m["pid"] = h.PID
				}
				if h.ProcessName != "" {
					m["process_name"] = h.ProcessName
				}
				if h.SessionID != "" {
					m["session_id"] = h.SessionID
				}
				if h.SessionTitle != "" {
					m["session_title"] = h.SessionTitle
				}
				if h.ProjectID != "" {
					m["project_id"] = h.ProjectID
				}
				if h.ProjectName != "" {
					m["project_name"] = h.ProjectName
				}
				if h.Handle != "" {
					m["handle"] = h.Handle
				}
				if h.Command != "" {
					m["command"] = h.Command
				}
				if h.Background {
					m["background"] = true
				}
				if h.ContainerID != "" {
					m["container_id"] = h.ContainerID
				}
				if h.ContainerName != "" {
					m["container_name"] = h.ContainerName
				}
				holderMaps = append(holderMaps, m)
			}
			details["holders"] = holderMaps
		}
		if mismatch {
			details["container_mismatch"] = true
		}
		if published != nil && (len(allHolders) > 0 || mismatch) {
			pubMap := map[string]any{
				"loopback_only": published.LoopbackOnly,
			}
			if published.ContainerID != "" {
				pubMap["container_id"] = published.ContainerID
			}
			if published.ContainerName != "" {
				pubMap["container_name"] = published.ContainerName
			}
			if published.HostIP != "" {
				pubMap["host_ip"] = published.HostIP
			}
			if published.HostPort > 0 {
				pubMap["host_port"] = int(published.HostPort)
			}
			details["published_container"] = pubMap
		}
	}
	return strings.Join(descriptions, " ")
}

// ObserveLoopbackEndpoint implements tools.LoopbackEndpointObserver.
func (p *DefaultLoopbackProvenance) ObserveLoopbackEndpoint(
	ctx context.Context,
	sessionID, workspaceDir string,
	peer netip.AddrPort,
) *api.LoopbackListenerFact {
	if p == nil || !peer.IsValid() {
		return nil
	}
	_, ev := p.InspectEndpoint(ctx, sessionID, workspaceDir, peer)
	if len(ev.Holders) == 0 && ev.PublishedContainer == nil {
		return nil
	}
	holders := make([]api.LoopbackListenerHolder, 0, len(ev.Holders))
	for _, h := range ev.Holders {
		var addr string
		if h.Addr.IsValid() {
			addr = h.Addr.String()
		}
		holders = append(holders, api.LoopbackListenerHolder{
			Kind:          h.Kind,
			Address:       addr,
			PID:           h.PID,
			ProcessName:   h.ProcessName,
			SessionID:     h.SessionID,
			SessionTitle:  h.SessionTitle,
			ProjectID:     h.ProjectID,
			ProjectName:   h.ProjectName,
			Handle:        h.Handle,
			Command:       h.Command,
			Background:    h.Background,
			ContainerID:   h.ContainerID,
			ContainerName: h.ContainerName,
		})
	}
	fact := &api.LoopbackListenerFact{
		ConnectedAddress:  peer.String(),
		Holders:           holders,
		ContainerMismatch: ev.ContainerMismatch,
		Description:       strings.TrimSpace(ev.Description),
	}
	if ev.PublishedContainer != nil {
		fact.PublishedContainer = &api.LoopbackPublishedContainer{
			ContainerID:   ev.PublishedContainer.ContainerID,
			ContainerName: ev.PublishedContainer.ContainerName,
			HostIP:        ev.PublishedContainer.HostIP,
			HostPort:      int(ev.PublishedContainer.HostPort),
			LoopbackOnly:  ev.PublishedContainer.LoopbackOnly,
		}
	}
	if len(holders) == 1 {
		h := holders[0]
		fact.Kind = h.Kind
		fact.Address = h.Address
		fact.PID = h.PID
		fact.ProcessName = h.ProcessName
		fact.SessionID = h.SessionID
		fact.SessionTitle = h.SessionTitle
		fact.ProjectID = h.ProjectID
		fact.ProjectName = h.ProjectName
		fact.Handle = h.Handle
		fact.Command = h.Command
		fact.Background = h.Background
		fact.ContainerID = h.ContainerID
		fact.ContainerName = h.ContainerName
	} else if len(holders) > 1 {
		fact.Ambiguous = true
	}
	return fact
}
