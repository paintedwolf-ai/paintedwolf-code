//go:build linux

package confine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/installbinding"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/linuxbus"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/socketref"
)

// probeTimeout bounds one helper run that establishes availability.
const probeTimeout = 15 * time.Second

// capabilityRetryInterval bounds how often an engine re-probes a host whose
// confinement was unavailable: a probe that timed out under load, or a
// restriction lifted by installing the package's AppArmor profile, recovers
// without restarting the engine.
const capabilityRetryInterval = 30 * time.Second

var linuxHost = capabilityCache{probe: probeCapabilities, now: time.Now}

// capabilityCache keeps an applied boundary for the process's lifetime and an
// unavailable one only until the retry interval passes.
type capabilityCache struct {
	mu       sync.Mutex
	probe    func() linuxsandbox.Capabilities
	now      func() time.Time
	caps     linuxsandbox.Capabilities
	probed   bool
	probedAt time.Time
}

func (c *capabilityCache) get() linuxsandbox.Capabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.probed && (c.caps.Available() || c.now().Sub(c.probedAt) < capabilityRetryInterval) {
		return c.caps
	}
	c.caps = c.probe()
	c.probed = true
	c.probedAt = c.now()
	return c.caps
}

// Available reports whether confined commands can run: every kernel capability
// is present and one helper run applied and attested a boundary.
func Available() bool { return linuxHost.get().Available() }

// SupportedRoutes captures the routes admitted by the current platform boundary.
func SupportedRoutes() RouteSupport {
	available := linuxHost.get().Available()
	return RouteSupport{ProcessSandbox: available, UnixSocketGrants: available, UnixDatagrams: available, DirectIP: available}
}

// LinuxCapabilities reports the facts behind Available, so the host can say
// why confinement is unavailable.
func LinuxCapabilities() (linuxsandbox.Capabilities, bool) { return linuxHost.get(), true }

func probeCapabilities() linuxsandbox.Capabilities {
	caps := linuxsandbox.Facts()
	if caps.FloorMet() {
		stderr, err := probeHelper()
		caps.RecordRun(err, stderr)
	}
	return caps
}

// probeHelper runs the helper once against a plan that only attests, so
// availability rests on a real application rather than on reading switches.
func probeHelper() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	plan := linuxsandbox.Plan{
		Version: linuxsandbox.PlanVersion,
		Probe:   true,
		Attest:  linuxsandbox.Attest{HostNamespaces: linuxsandbox.HostNamespaces()},
		Network: linuxsandbox.Network{Mode: linuxsandbox.NetworkDeny},
	}
	raw, err := plan.Encode()
	if err != nil {
		return "", err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	if err := installbinding.Verify(self); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, helperFlag, profileFDFlag, strconv.Itoa(helperProfileFD), "--", self)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.ExtraFiles = []*os.File{pr}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = pw.Write(raw)
	}()
	err = helperProbeRunner()(cmd)
	_ = pr.Close()
	return stderr.String(), err
}

var helperProbeRun struct {
	sync.Mutex
	run func(*exec.Cmd) error
}

// SetHelperProbeRunner replaces how the availability probe runs the helper.
// The protected Linux launch starts every confinement helper outside its
// namespace, so the probe must run where the helper will.
func SetHelperProbeRunner(run func(*exec.Cmd) error) {
	helperProbeRun.Lock()
	helperProbeRun.run = run
	helperProbeRun.Unlock()
}

func helperProbeRunner() func(*exec.Cmd) error {
	helperProbeRun.Lock()
	defer helperProbeRun.Unlock()
	if helperProbeRun.run != nil {
		return helperProbeRun.run
	}
	return (*exec.Cmd).Run
}

// renderProfile is the boundary plan the Linux helper applies.
func renderProfile(c Confinement) (string, error) {
	if err := validateSocketRealization(c.SocketGrants, socketref.RetainedObject); err != nil {
		return "", err
	}
	if len(c.View.DeniedLoopbackPorts) > 0 {
		// A FUSE view has no listener, and the plan cannot express a refused port.
		return "", &linuxsandbox.Unsupported{Code: linuxsandbox.UnsupportedNetworkGrant, Detail: "denied loopback ports"}
	}
	rules, err := filesystemRules(c)
	if err != nil {
		return "", err
	}
	fs, err := compileFilesystemPlan(rules)
	if err != nil {
		return "", err
	}
	plan := linuxsandbox.Plan{
		Version:        linuxsandbox.PlanVersion,
		ProcessControl: c.ProcessControl,
		Attest:         linuxsandbox.Attest{HostNamespaces: linuxsandbox.HostNamespaces()},
		Filesystem:     fs,
		Network:        networkPlan(c),
	}
	for _, grant := range plan.Network.SocketGrants {
		if grant.CredentialRead {
			policy, err := linuxbus.LoadCredentialReadPolicy()
			if err != nil {
				return "", err
			}
			plan.Network.CredentialReadPolicy = &policy
			break
		}
	}
	if err := plan.Validate(); err != nil {
		return "", err
	}
	raw, err := plan.Encode()
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// hostResolvers lists the resolvers a direct IP sandbox relays names to.
var hostResolvers = func() []string {
	conf, err := os.ReadFile("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	return linuxsandbox.HostResolvers(string(conf))
}

// networkPlan carries the network axis with the same derivations BoundaryOf
// reports, so what the helper refuses is what the host would have claimed.
func networkPlan(c Confinement) linuxsandbox.Network {
	n := linuxsandbox.Network{
		Mode:                 c.Network.Name(),
		SessionSocketRoot:    sessionSocketRoot(c),
		LoopbackConnect:      c.Network == NetworkDirectIP || c.LoopbackConnect,
		LoopbackConnectPorts: append([]uint16(nil), c.LoopbackConnectPorts...),
		Listen:               c.Network == NetworkDirectIP || c.Browser || c.LocalListen,
		ListenPorts:          append([]uint16(nil), c.LocalListenPorts...),
		ProxyAddr:            c.ProxyAddr,
		SocksProxyAddr:       c.SocksProxyAddr,
		Browser:              c.Browser,
	}
	if n.SessionSocketRoot != "" {
		n.ReviewedSocketRoots = reviewedSocketDirectories(c)
	}
	for _, p := range c.DirectIPPermits {
		n.DirectIPPermits = append(n.DirectIPPermits, linuxsandbox.DirectIPPermit{Protocol: p.Protocol, Port: p.Port})
	}
	n.SocketGrants = socketPlan(c.SocketGrants)
	if c.Network == NetworkDirectIP {
		n.Resolvers = hostResolvers()
	}
	return n
}

// applyAndExec runs the plan. Outside the namespaces it relaunches the helper
// inside them and relays for it; inside, it applies the boundary and
// supervises the target.
func applyAndExec(profile []byte, resolved string, target []string) error {
	plan, err := linuxsandbox.DecodePlan(profile)
	if err != nil {
		return err
	}
	if !linuxsandbox.Inside(plan) {
		releaseSockets, err := linuxsandbox.OwnSocketReferences(plan)
		if err != nil {
			return err
		}
		defer releaseSockets()
		self, err := os.Executable()
		if err != nil {
			return err
		}
		reportHelpers, err := launchHelperReport()
		if err != nil {
			return err
		}
		args, inherited, err := pinnedNamespaceTransport(os.Args[1:])
		if err != nil {
			return err
		}
		defer func() {
			for _, file := range inherited {
				_ = file.Close()
			}
		}()
		marker, err := dupLineageMarkerForChild()
		if err != nil {
			return err
		}
		if marker != nil {
			defer func() { _ = marker.Close() }()
		}
		code, sig, ended, err := linuxsandbox.Relaunch(self, args, profile, plan.Network, linuxsandbox.Channels{
			Marker: marker, Refusals: helperRefusalFile(), Inherited: inherited, Helpers: reportHelpers,
		})
		if err != nil {
			return err
		}
		writeSettlement(helperSettleFDArg, ended, code, sig)
		if sig != 0 {
			linuxsandbox.ExitWithSignal(sig)
		}
		exitHelper(code)
	}
	linuxsandbox.HoldSignals()
	if err := linuxsandbox.Enter(plan); err != nil {
		return err
	}
	if plan.Probe {
		exitHelper(0)
	}
	var files []uintptr
	if helperPinnedReadyFDArg >= 0 {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		resolved, target, files, err = pinnedFinalTarget(self, target)
		if err != nil {
			return err
		}
	} else if err := applyProcessAttributes(helperProcessAttributes); err != nil {
		return err
	}
	// Only the target's tree should hold the marker once it runs.
	releaseMarker := func() {
		closePinnedHelperInputs()
		if hasLineageMarker() {
			_ = syscall.Close(lineage.ChildFD)
		}
	}
	code, sig, ended, err := linuxsandbox.Supervise(resolved, target, os.Environ(), files, releaseMarker)
	if err != nil {
		return ClassifyExecError(resolved, err)
	}
	if ended.Count < 0 {
		linuxsandbox.ReportSettledUnavailable()
	} else {
		linuxsandbox.ReportSettled(ended)
	}
	if sig != 0 {
		linuxsandbox.ReportSignal(sig)
	}
	exitHelper(code)
	return nil
}

// hasLineageMarker reports whether this helper holds the descendant marker at
// its documented descriptor, without wrapping it in an *os.File finalizer.
func hasLineageMarker() bool {
	_, err := unix.FcntlInt(uintptr(lineage.ChildFD), unix.F_GETFD, 0)
	return err == nil
}

// dupLineageMarkerForChild returns a private cloexec duplicate of the lineage
// marker for cmd.ExtraFiles so no *os.File GC finalizer can ever close
// lineage.ChildFD in the outer helper while its forwarder dials the broker.
func dupLineageMarkerForChild() (*os.File, error) {
	if !hasLineageMarker() {
		return nil, nil
	}
	dupFD, err := unix.FcntlInt(uintptr(lineage.ChildFD), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(dupFD), "lineage-marker-child"), nil
}

// planCompiler expresses the ordered filesystem rules as Landlock grants and
// the mounts that carve denials out of them. Later rules override earlier
// ones, exactly as the rendered profile reads.
type planCompiler struct {
	fs linuxsandbox.Filesystem
	// grants are the write grants so far, which decide whether a later deny
	// needs a mount or is already refused by Landlock.
	grants      []string
	readOnly    map[string]bool
	hidden      map[string]bool
	restored    map[string]bool
	view        ViewBoundary
	loaderFiles map[string][]string
	readDirs    int64
}

var lastPlanReadDirs atomic.Int64

func compileFilesystemPlan(rules FilesystemRules) (linuxsandbox.Filesystem, error) {
	pc := &planCompiler{
		readOnly:    map[string]bool{},
		hidden:      map[string]bool{},
		restored:    map[string]bool{},
		view:        rules.view,
		loaderFiles: map[string][]string{},
	}
	for _, rule := range rules.pathRules {
		pc.fs.PathRules = append(pc.fs.PathRules, rule.Rule)
	}
	for _, rule := range rules.rules {
		switch rule.op {
		case opRead:
			pc.readRule(rule)
		case opReadData:
			pc.closeFolders(rule)
		case opWrite, opWriteData:
			if rule.controlPlaneWrite {
				for _, match := range rule.matches {
					pc.fs.ControlPlaneWriteFiles = append(pc.fs.ControlPlaneWriteFiles, match.literal)
					if rule.writeOnly {
						pc.fs.WriteOnlyFiles = append(pc.fs.WriteOnlyFiles, match.literal)
					}
				}
			}
			if err := pc.writeRule(rule); err != nil {
				lastPlanReadDirs.Store(pc.readDirs)
				return linuxsandbox.Filesystem{}, err
			}
		case opStart: // The path rules above decide starts.
		case opUnlink:
			for _, match := range rule.matches {
				if match.byName {
					pc.fs.HeldEntries = append(pc.fs.HeldEntries, match.literal)
				} else {
					pc.fs.PinnedAncestors = append(pc.fs.PinnedAncestors, match.literal)
				}
			}
		case opCreate:
			for _, match := range rule.matches {
				if match.subpath != "" {
					pc.fs.HeldNames = append(pc.fs.HeldNames, match.subpath)
				} else {
					pc.fs.HeldFolders = append(pc.fs.HeldFolders, match.literal)
				}
			}
		case opReadMetadata:
			// A placeholder's own directories carry traversal into a restored path.
		}
	}
	for p := range pc.readOnly {
		// A read restoration beneath a placeholder has nothing to cover until it
		// is mounted, and the helper seals it unless a write grant reaches it.
		if pc.restored[p] && coveredBy(pc.hidden, p) {
			pc.fs.WriteRoots = slices.DeleteFunc(pc.fs.WriteRoots, func(root string) bool { return root == p })
			continue
		}
		pc.fs.ReadOnly = append(pc.fs.ReadOnly, p)
	}
	for p := range pc.hidden {
		// A placeholder inside a placeholder has no mountpoint to cover.
		if !pc.concealed(filepath.Dir(p)) {
			pc.fs.Hidden = append(pc.fs.Hidden, p)
		}
	}
	for p := range pc.restored {
		if coveredBy(pc.hidden, p) || coveredBy(pc.readOnly, p) {
			pc.fs.Restored = append(pc.fs.Restored, p)
		}
	}
	lastPlanReadDirs.Store(pc.readDirs)
	return pc.fs, nil
}

// readRule turns read denials into hidden placeholders and later read allows
// beneath them into restorations. Reads everywhere are Landlock's rule on /.
func (pc *planCompiler) readRule(rule fsRule) {
	if rule.everywhere {
		return
	}
	for _, m := range rule.matches {
		path := m.literal
		if path == "" {
			path = m.subpath
		}
		if path == "" {
			continue
		}
		if !rule.allow {
			pc.hidden[path] = true
			delete(pc.restored, path)
			continue
		}
		lift(pc.hidden, path, m.subpath != "")
		if coveredBy(pc.hidden, path) {
			pc.restored[path] = true
		}
	}
}

// closeFolders hides what the folders hold, with what stays open there restored.
func (pc *planCompiler) closeFolders(rule fsRule) {
	for _, m := range rule.matches {
		pc.hidden[m.subpath] = true
		pc.fs.Closed = append(pc.fs.Closed, m.subpath)
		for _, open := range slices.Concat(m.except, slices.DeleteFunc(slices.Clone(m.exceptEntries), func(entry string) bool { return !opensWhole(entry) })) {
			pc.restored[open] = true
		}
	}
}

func (pc *planCompiler) writeRule(rule fsRule) error {
	loaderNames := ruleLoaderNames(rule.matches)
	for _, m := range rule.matches {
		if underCuratedDev(m) {
			continue
		}
		if name := loaderName(m); name != "" {
			if !rule.allow && !pc.grantOverlaps(m.subpath) {
				continue
			}
			if !rule.allow && coveredByList(pc.grants, m.subpath) {
				// Files named at any depth are also held by name, so one created
				// after launch cannot bypass the floor.
				pc.fs.ReadOnlyNames = append(pc.fs.ReadOnlyNames, linuxsandbox.NamedFloor{Below: m.subpath, Name: name})
			}
			for _, path := range pc.loaderPaths(m.subpath, name, loaderNames[m.subpath]) {
				// A loader path names one file, never a subtree.
				if rule.allow {
					pc.allowWrite(path, false)
				} else {
					pc.denyWrite(path, m.except, false)
				}
			}
			continue
		}
		paths, err := writeMatchPaths(m)
		if err != nil {
			return err
		}
		for _, path := range paths {
			if rule.allow {
				pc.allowWrite(path, m.subpath != "")
			} else {
				pc.denyWrite(path, m.except, m.subpath != "")
			}
		}
	}
	return nil
}

func ruleLoaderNames(matches []fsMatch) map[string][]string {
	var out map[string][]string
	for _, m := range matches {
		if name := loaderName(m); name != "" {
			if out == nil {
				out = map[string][]string{}
			}
			out[m.subpath] = append(out[m.subpath], name)
		}
	}
	return out
}

func (pc *planCompiler) grantOverlaps(subpath string) bool {
	return coveredByList(pc.grants, subpath) || coversAny(subpath, pc.grants)
}

func (pc *planCompiler) loaderPaths(subpath, name string, batch []string) []string {
	all, ok := pc.loaderFiles[subpath]
	if !ok {
		if len(batch) == 0 {
			batch = []string{name}
		}
		if roots := pc.matchingViewRoots(subpath); len(roots) > 0 {
			seen := map[string]bool{}
			for _, vr := range roots {
				for _, mapped := range pc.viewRootLoaderPaths(vr, batch) {
					if fspath.PathAtOrUnder(mapped, subpath) && !seen[mapped] {
						seen[mapped] = true
						all = append(all, mapped)
					}
				}
			}
		} else {
			inv := namedFilesBelowInventory(subpath, agentPolicyWalkBudget, batch...)
			pc.readDirs += inv.ReadDirs
			all = inv.Files
		}
		pc.loaderFiles[subpath] = all
	}
	var out []string
	for _, p := range all {
		if strings.EqualFold(filepath.Base(p), name) {
			out = append(out, p)
		}
	}
	return out
}

func (pc *planCompiler) matchingViewRoots(subpath string) []ViewRootBoundary {
	var out []ViewRootBoundary
	for _, vr := range pc.view.Roots {
		if vr.WorkspacePath == "" {
			continue
		}
		if fspath.PathAtOrUnder(vr.WorkspacePath, subpath) || fspath.PathAtOrUnder(subpath, vr.WorkspacePath) {
			out = append(out, vr)
		}
	}
	return out
}

func (pc *planCompiler) viewRootLoaderPaths(vr ViewRootBoundary, batch []string) []string {
	removed := map[string]bool{}
	for _, r := range vr.Inventory.Removed {
		removed[r] = true
	}
	seen := map[string]bool{}
	var out []string
	addRel := func(rel string) {
		rel = filepath.ToSlash(rel)
		if removed[rel] || !foldsToAny(filepath.Base(rel), batch) {
			return
		}
		mapped := filepath.Join(vr.WorkspacePath, filepath.FromSlash(rel))
		if !seen[mapped] {
			seen[mapped] = true
			out = append(out, mapped)
		}
	}
	for _, rel := range vr.Inventory.Files {
		addRel(rel)
	}
	if !vr.Inventory.Complete && vr.Inventory.Generation == 0 && vr.SourcePath != "" {
		inv := namedFilesBelowInventory(vr.SourcePath, agentPolicyWalkBudget, batch...)
		pc.readDirs += inv.ReadDirs
		for _, p := range inv.Files {
			if rel, err := filepath.Rel(vr.SourcePath, p); err == nil {
				addRel(rel)
			}
		}
	}
	return out
}

// lift removes the denial a later allow overrides: the rules are last-match, so
// a subtree allow also overrides every denial beneath it.
func lift(denied map[string]bool, path string, subtree bool) {
	delete(denied, path)
	if !subtree {
		return
	}
	for p := range denied {
		if fspath.PathAtOrUnder(p, path) {
			delete(denied, p)
		}
	}
}

// allowWrite grants the path to Landlock and restores it beneath any mask.
func (pc *planCompiler) allowWrite(path string, subtree bool) {
	st, err := os.Stat(path)
	switch {
	case err == nil && !st.IsDir():
		pc.fs.WriteFiles = append(pc.fs.WriteFiles, path)
	case !subtree:
		// A literal grant never grants a subtree root. An existing folder or
		// unstatable path stays ungranted; an absent literal stays a file grant
		// so approved literal file creation does not widen to WriteRoots.
		if err == nil || !errors.Is(err, os.ErrNotExist) {
			return
		}
		pc.fs.WriteFiles = append(pc.fs.WriteFiles, path)
	default:
		pc.fs.WriteRoots = append(pc.fs.WriteRoots, path)
	}
	pc.grants = append(pc.grants, path)
	lift(pc.readOnly, path, subtree)
	if coveredBy(pc.readOnly, path) || coveredBy(pc.hidden, path) {
		pc.restored[path] = true
	}
}

// denyWrite masks a path read-only when a grant would otherwise reach it; its
// exceptions are restored. Only a path still behind its placeholder needs no
// mask: one a restoration brought back is as reachable as any other.
//
// A subtree denial also overrides the earlier grants beneath it, and those stay
// masked even when no grant reaches the denied path itself.
func (pc *planCompiler) denyWrite(path string, except []string, subtree bool) {
	if subtree {
		for _, grant := range pc.grants {
			if grant != path && fspath.PathAtOrUnder(grant, path) && !coveredByList(except, grant) {
				pc.readOnly[grant] = true
			}
		}
	}
	if pc.concealed(path) || !coveredByList(pc.grants, path) {
		return
	}
	pc.readOnly[path] = true
	for _, e := range except {
		if strings.TrimSpace(e) != "" {
			pc.restored[e] = true
		}
	}
}

// concealed reports whether the nearest placeholder or restoration at or above
// path is a placeholder. A restoration of the same path covers its placeholder.
func (pc *planCompiler) concealed(path string) bool {
	nearest, hidden := -1, false
	for ancestor := range pc.hidden {
		if fspath.PathAtOrUnder(path, ancestor) && len(ancestor) > nearest {
			nearest, hidden = len(ancestor), true
		}
	}
	for ancestor := range pc.restored {
		if fspath.PathAtOrUnder(path, ancestor) && len(ancestor) >= nearest {
			nearest, hidden = len(ancestor), false
		}
	}
	return hidden
}

// loaderName is the basename a write filter protects at any depth below its
// root, or empty for any other filter.
func loaderName(m fsMatch) string {
	if m.regex == "" || m.subpath == "" {
		return ""
	}
	for _, location := range protectedpath.AgentPolicyLocations() {
		if location.Name != "" && location.NameRegex() == m.regex {
			return location.Name
		}
	}
	return ""
}

// writeMatchPaths lists the paths one write filter names. A basename family
// below a root is the one structural pattern the plan can express: the files
// present at launch are masked, and the plan holds the name for the rest.
func writeMatchPaths(m fsMatch) ([]string, error) {
	switch {
	case m.regex != "" && m.subpath != "":
		if name := loaderName(m); name != "" {
			return namedFilesBelow(m.subpath, name), nil
		}
		return nil, &linuxsandbox.Unsupported{Code: linuxsandbox.UnsupportedFilesystemRule, Detail: m.regex}
	case m.regex != "":
		return nil, &linuxsandbox.Unsupported{Code: linuxsandbox.UnsupportedFilesystemRule, Detail: m.regex}
	case m.literal != "":
		return []string{m.literal}, nil
	case m.subpath != "":
		return []string{m.subpath}, nil
	}
	return nil, nil
}

// underCuratedDev reports a device sink or device denial; the helper builds
// /dev itself, so none of them needs a rule.
func underCuratedDev(m fsMatch) bool {
	return strings.HasPrefix(m.literal, "/dev/") || strings.HasPrefix(m.subpath, "/dev/") || strings.HasPrefix(m.regex, "^/dev/")
}

// agentPolicyWalkBudget bounds the entries one launch inspects for loader
// files named at any depth. A tree past it protects only what was seen.
const agentPolicyWalkBudget = 200_000

// namedFilesBelow lists the regular files below root, outside .git, whose name
// folds to any of names.
func namedFilesBelow(root string, names ...string) []string {
	return namedFilesBelowInventory(root, agentPolicyWalkBudget, names...).Files
}

// namedFilesBelowInventory scans root for regular files outside .git whose
// basename folds to any of names, tracking actual OS directory reads and
// reporting Complete=false if any directory cannot be read or budget is exhausted.
func namedFilesBelowInventory(root string, budget int, names ...string) PolicyFileInventory {
	if strings.TrimSpace(root) == "" || len(names) == 0 {
		return PolicyFileInventory{Complete: true}
	}
	if budget <= 0 {
		return PolicyFileInventory{Complete: false}
	}
	st, err := os.Lstat(root)
	if err != nil {
		return PolicyFileInventory{Complete: os.IsNotExist(err)}
	}
	if !st.IsDir() {
		return PolicyFileInventory{Complete: true}
	}
	inv := PolicyFileInventory{Complete: true}
	remaining := budget
	var walk func(dir string) bool
	walk = func(dir string) bool {
		if remaining <= 0 {
			inv.Complete = false
			return false
		}
		inv.ReadDirs++
		entries, err := os.ReadDir(dir)
		if err != nil {
			inv.Complete = false
			return true
		}
		for _, e := range entries {
			if remaining--; remaining < 0 {
				inv.Complete = false
				return false
			}
			name := e.Name()
			switch {
			case e.Type().IsRegular() && foldsToAny(name, names):
				inv.Files = append(inv.Files, filepath.Join(dir, name))
			case e.IsDir():
				if strings.EqualFold(name, ".git") {
					continue
				}
				if !walk(filepath.Join(dir, name)) {
					return false
				}
			}
		}
		return true
	}
	if !walk(root) {
		slog.Warn("agent policy write floor covers only part of the tree",
			"component", "sandbox", "root", root, "entries", budget)
	}
	return inv
}

func foldsToAny(name string, targets []string) bool {
	for _, target := range targets {
		if strings.EqualFold(name, target) {
			return true
		}
	}
	return false
}

func coversAny(ancestor string, paths []string) bool {
	for _, p := range paths {
		if fspath.PathAtOrUnder(p, ancestor) {
			return true
		}
	}
	return false
}

func coveredBy(set map[string]bool, path string) bool {
	for ancestor := range set {
		if fspath.PathAtOrUnder(path, ancestor) {
			return true
		}
	}
	return false
}

func coveredByList(list []string, path string) bool {
	for _, ancestor := range list {
		if fspath.PathAtOrUnder(path, ancestor) {
			return true
		}
	}
	return false
}
