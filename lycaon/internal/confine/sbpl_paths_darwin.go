//go:build darwin

package confine

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/socketref"
)

// sbplProfile holds a rendered macOS Seatbelt profile and its out-of-band path
// parameters. Ordinary valid-UTF-8 paths stay inline; paths containing special
// syntax bytes or invalid UTF-8 pass their special prefix through
// sandbox_init_with_parameters so no path bytes reach SBPL's ${...} expander.
type sbplProfile struct {
	Source string
	Params []string
}

type sbplPathKind string

const (
	sbplLiteral sbplPathKind = "literal"
	sbplSubpath sbplPathKind = "subpath"
)

// sbplPathRuleWriter is the single encoder that turns filesystem paths into
// SBPL path filters. Ordinary valid-UTF-8 paths stay inline; paths containing
// special bytes or invalid UTF-8 pass their special prefix through
// sandbox_init_with_parameters (joined with any ordinary tail via
// string-append).
type sbplPathRuleWriter struct {
	keys   map[string]string
	params []string
}

func (w *sbplPathRuleWriter) param(value string) string {
	if w.keys == nil {
		w.keys = map[string]string{}
	}
	key, ok := w.keys[value]
	if !ok {
		key = "P" + strconv.Itoa(len(w.params)/2)
		w.keys[value] = key
		w.params = append(w.params, key, value)
	}
	return "(param " + sbplString(key) + ")"
}

func (w *sbplPathRuleWriter) pathRule(kind sbplPathKind, path string) string {
	if !sbplPathNeedsParam(path) {
		return "(" + string(kind) + " " + sbplString(path) + ")"
	}
	prefix, suffix := splitSBPLParamPrefix(path)
	paramExpr := w.param(prefix)
	if suffix == "" {
		return "(" + string(kind) + " " + paramExpr + ")"
	}
	return "(" + string(kind) + " (string-append " + paramExpr + " " + sbplString(suffix) + "))"
}

// sbplPathNeedsParam reports whether path contains invalid UTF-8 or any byte
// that SBPL's string reader or ${...} expander could alter. Valid non-ASCII
// UTF-8 stays inline so accented home directories avoid libsandbox's quadratic
// parameter lookup.
func sbplPathNeedsParam(path string) bool {
	if !utf8.ValidString(path) {
		return true
	}
	for i := 0; i < len(path); i++ {
		b := path[i]
		if b < 0x20 || b == 0x7f || b == '$' || b == '"' || b == '\\' {
			return true
		}
	}
	return false
}

// splitSBPLParamPrefix splits path right after the last component that needs a
// parameter, so thousands of ordinary paths beneath one special ancestor share
// a single parameter via (string-append (param "P0") "/ordinary/tail").
func splitSBPLParamPrefix(path string) (prefix, suffix string) {
	best := len(path)
	for i := len(path) - 1; i > 0; i-- {
		if path[i] != '/' {
			continue
		}
		if !sbplPathNeedsParam(path[i:]) {
			best = i
		} else {
			break
		}
	}
	if best == len(path) {
		return path, ""
	}
	return path[:best], path[best:]
}

// sbplString renders a Scheme string literal for SBPL, escaping backslashes and quotes.
func sbplString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	s = strings.ReplaceAll(s, "\t", `\t`)
	return `"` + s + `"`
}

func renderSeatbeltProfile(c Confinement, sockets socketref.Adapter, paths *sbplPathRuleWriter) (sbplProfile, error) {
	if sockets.CommandEndpoint {
		if err := validateSocketRealization(c.SocketGrants, socketref.RetainedObject); err != nil {
			return sbplProfile{}, err
		}
		if err := c.SocketError(); err != nil {
			return sbplProfile{}, err
		}
		for _, grant := range c.SocketGrants {
			if c.socketEndpoints[socketEndpointKey(grant.Binding, "unix")] == "" || c.socketEndpoints[socketEndpointKey(grant.Binding, "unixgram")] == "" {
				return sbplProfile{}, &SocketResolveError{Code: SocketResolveChanged, Path: grant.ApprovedPath, Err: socketref.ErrUnbound}
			}
		}
		for _, own := range c.OwnSockets {
			if own.Binding.Mode() != socketref.RetainedObject || c.socketEndpoints[socketEndpointKey(own.Binding, "unix")] == "" || c.socketEndpoints[socketEndpointKey(own.Binding, "unixgram")] == "" {
				return sbplProfile{}, &SocketResolveError{Code: SocketResolveChanged, Path: own.Path, Err: socketref.ErrUnbound}
			}
		}
	} else if err := validateSocketRealization(c.SocketGrants, socketref.KernelPathname); err != nil {
		return sbplProfile{}, err
	}
	var b strings.Builder
	deny := denyReport(c.refusalTag, "")
	denyDir := denyReport(c.refusalTag, " "+refusalDirectoryMarker)
	b.WriteString("(version 1)\n")
	b.WriteString("(deny default" + deny + ")\n")
	writeProcessAllows(&b, c.ProcessControl)
	if c.Browser {
		writeBrowserAllows(&b)
	}
	if err := writeFilesystemRules(&b, paths, c, deny, denyDir); err != nil {
		return sbplProfile{}, err
	}
	if err := writeNetworkRules(&b, paths, c); err != nil {
		return sbplProfile{}, err
	}
	writeViewListenerDenials(&b, c.View, deny)
	writeHostCapabilityDenials(&b, deny)
	return sbplProfile{Source: b.String(), Params: paths.params}, nil
}

// denyReport is the modifier a deny rule carries so the kernel's report of
// what it refused names the action (and optional marker); empty when unbound.
func denyReport(tag, suffix string) string {
	if tag == "" {
		return ""
	}
	return " (with message " + sbplString(refusalTagPrefix+tag+suffix) + ")"
}

func writeProcessAllows(b *strings.Builder, processControl bool) {
	b.WriteString("(allow process-fork)\n")
	b.WriteString("(allow process-exec*)\n")
	// Child signaling stays within the same boundary.
	if processControl {
		b.WriteString("(allow signal)\n")
	} else {
		b.WriteString("(allow signal (target same-sandbox))\n")
	}
	b.WriteString("(allow sysctl-read)\n")
	// Where macOS gates statfs and volume-space attributes, denial rounds the
	// values and reports a refusal for every program that asks.
	b.WriteString("(allow system-info (info-type \"vfs.disk-space\"))\n")
	b.WriteString("(allow mach-lookup)\n")
	b.WriteString("(allow ipc-posix-shm)\n")
	b.WriteString("(allow ipc-sysv-shm ipc-sysv-sem)\n")
	// Interactive terminals require ioctl access to pseudo-terminals.
	b.WriteString("(allow file-ioctl)\n")
	b.WriteString("(allow pseudo-tty)\n")
}

func writeBrowserAllows(b *strings.Builder) {
	b.WriteString("(allow process*)\n")
	b.WriteString("(allow process-info-pidinfo)\n")
	b.WriteString("(allow sysctl*)\n")
	b.WriteString("(allow mach*)\n")
	b.WriteString("(allow iokit*)\n")
	b.WriteString("(allow ipc*)\n")
	b.WriteString("(allow system-socket)\n")
	b.WriteString("(allow user-preference-read)\n")
	b.WriteString("(allow distributed-notification-post)\n")
	b.WriteString("(allow dynamic-code-generation)\n")
	b.WriteString("(allow hid-control)\n")
	b.WriteString("(allow file-map-executable)\n")
	b.WriteString("(allow file-clone)\n")
	b.WriteString("(allow nvram-get)\n")
	b.WriteString("(allow appleevent-send)\n")
	b.WriteString("(allow device-microphone)\n")
	b.WriteString("(allow device-camera)\n")
}

func writeFilesystemRules(b *strings.Builder, paths *sbplPathRuleWriter, c Confinement, deny, denyDir string) error {
	rules, err := filesystemRules(c)
	if err != nil {
		return err
	}
	rules.render(b, paths, deny, denyDir)
	return nil
}

func writeHostCapabilityDenials(b *strings.Builder, deny string) {
	b.WriteString("(deny mach-lookup\n")
	b.WriteString("  (global-name \"com.apple.system.powerd\")\n")
	b.WriteString("  (global-name \"com.apple.PowerManagement.control\")\n")
	if deny != "" {
		b.WriteString("  " + strings.TrimSpace(deny) + "\n")
	}
	b.WriteString(")\n")
	// A process that could detach its own view would lose the only path to its work.
	b.WriteString("(deny file-mount" + deny + ")\n")
	b.WriteString("(deny file-unmount" + deny + ")\n")
}

func (op fsOperation) sbpl() string {
	switch op {
	case opRead:
		return "file-read*"
	case opReadMetadata:
		return "file-read-metadata"
	case opWriteData:
		return "file-write-data"
	case opUnlink:
		return "file-write-unlink"
	case opCreate:
		return "file-write-create"
	default:
		return "file-write*"
	}
}

// render writes the rules; deny carries each deny block's report modifier, and
// denyDir carries the directory-creation modifier for file-write-create twins.
func (r FilesystemRules) render(b *strings.Builder, paths *sbplPathRuleWriter, deny, denyDir string) {
	for _, rule := range r.rules {
		if rule.op == opCreate {
			continue
		}
		effect, modifier := "allow", ""
		if !rule.allow {
			effect, modifier = "deny", deny
		}
		if rule.everywhere {
			b.WriteString("(" + effect + " " + rule.op.sbpl() + modifier + ")\n")
			continue
		}
		b.WriteString("(" + effect + " " + rule.op.sbpl() + "\n")
		for _, m := range rule.matches {
			m.render(b, paths, "  ")
		}
		if modifier != "" {
			b.WriteString("  " + strings.TrimSpace(modifier) + "\n")
		}
		b.WriteString(")\n")
	}
	if denyDir != "" {
		// Directory-typed file-write-create twins let macOS reports distinguish a
		// refused folder creation from a refused file creation. Because a rule on
		// the exact operation outranks file-write*, the outside-write-roots rule
		// excludes every write allow with require-not, and write allows after a
		// write deny emit matching directory-create allows to preserve precedence.
		trimmedDenyDir := strings.TrimSpace(denyDir)
	allowEverywhere := false
	var allowMatches []fsMatch
	for _, rule := range r.rules {
		if rule.op != opWrite || !rule.allow {
			continue
		}
		if rule.everywhere {
			allowEverywhere = true
			break
		}
		for _, m := range rule.matches {
			if m.literal != "" || m.regex != "" || strings.TrimSpace(m.subpath) != "" {
				allowMatches = append(allowMatches, m)
			}
		}
	}
	if !allowEverywhere {
		b.WriteString("(deny file-write-create\n")
		if len(allowMatches) == 0 {
			b.WriteString("  (vnode-type DIRECTORY)\n")
		} else {
			b.WriteString("  (require-all\n    (vnode-type DIRECTORY)\n")
			for _, m := range allowMatches {
				b.WriteString("    (require-not\n")
				m.render(b, paths, "      ")
				b.WriteString("    )\n")
			}
			b.WriteString("  )\n")
		}
		b.WriteString("  " + trimmedDenyDir + "\n)\n")
	}
	seenWriteDeny := false
	for _, rule := range r.rules {
		if rule.op != opWrite {
			continue
		}
		if rule.allow && !seenWriteDeny {
			continue
		}
		effect, modifier := "allow", ""
		if !rule.allow {
			seenWriteDeny = true
			effect, modifier = "deny", trimmedDenyDir
		}
		if rule.everywhere {
			b.WriteString("(" + effect + " file-write-create\n  (vnode-type DIRECTORY)\n")
			if modifier != "" {
				b.WriteString("  " + modifier + "\n")
			}
			b.WriteString(")\n")
			continue
		}
		var matches []fsMatch
		for _, m := range rule.matches {
			if m.literal != "" || m.regex != "" || strings.TrimSpace(m.subpath) != "" {
				matches = append(matches, m)
			}
		}
		if len(matches) == 0 {
			continue
		}
		b.WriteString("(" + effect + " file-write-create\n  (require-all\n    (vnode-type DIRECTORY)\n")
		if len(matches) == 1 {
			matches[0].render(b, paths, "    ")
		} else {
			b.WriteString("    (require-any\n")
			for _, m := range matches {
				m.render(b, paths, "      ")
			}
			b.WriteString("    )\n")
		}
		b.WriteString("  )\n")
		if modifier != "" {
			b.WriteString("  " + modifier + "\n")
		}
		b.WriteString(")\n")
	}
	}
	// These come last: an allow of the directory rules would reopen them.
	// Seatbelt does not tell a new folder from one that is moved, exchanged or
	// cloned to the name, so a name refuses both or neither. Only the rule for
	// folders carries the folder marker.
	writeCreate := func(m fsMatch, kind, modifier string) {
		b.WriteString("(deny " + opCreate.sbpl() + "\n  (require-all\n    " + kind + "\n")
		m.render(b, paths, "    ")
		b.WriteString("  )\n")
		if modifier != "" {
			b.WriteString("  " + strings.TrimSpace(modifier) + "\n")
		}
		b.WriteString(")\n")
	}
	for _, rule := range r.rules {
		if rule.op != opCreate {
			continue
		}
		for _, m := range rule.matches {
			writeCreate(m, "(require-not (vnode-type DIRECTORY))", deny)
			if !m.newFolder {
				writeCreate(m, "(vnode-type DIRECTORY)", denyDir)
			}
		}
	}
}

func (m fsMatch) render(b *strings.Builder, paths *sbplPathRuleWriter, indent string) {
	switch {
	case m.literal != "":
		b.WriteString(indent + paths.pathRule(sbplLiteral, m.literal) + "\n")
	case m.regex != "" && m.subpath != "":
		b.WriteString(indent + "(require-all\n" + indent + "  " + paths.pathRule(sbplSubpath, m.subpath) + "\n")
		b.WriteString(indent + "  (regex " + sbplString(m.regex) + ")\n" + indent + ")\n")
	case m.regex != "":
		b.WriteString(indent + "(regex " + sbplString(m.regex) + ")\n")
	case len(m.except) == 0:
		if strings.TrimSpace(m.subpath) == "" {
			return
		}
		b.WriteString(indent + paths.pathRule(sbplSubpath, m.subpath) + "\n")
	default:
		if strings.TrimSpace(m.subpath) == "" {
			return
		}
		b.WriteString(indent + "(require-all\n" + indent + "  " + paths.pathRule(sbplSubpath, m.subpath) + "\n")
		for _, path := range m.except {
			if strings.TrimSpace(path) == "" {
				continue
			}
			b.WriteString(indent + "  (require-not " + paths.pathRule(sbplSubpath, path) + ")\n")
		}
		b.WriteString(indent + ")\n")
	}
}
