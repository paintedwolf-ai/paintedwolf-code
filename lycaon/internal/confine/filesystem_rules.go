package confine

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathrule"
)

// FilesystemAccess names the operation a boundary verdict answers.
type FilesystemAccess string

const (
	AccessRead  FilesystemAccess = "read"
	AccessWrite FilesystemAccess = "write"
)

// FloorLayer places a filesystem deny in the reviewed-authority ordering.
type FloorLayer string

const (
	// FloorOutsideWriteRoots is the profile's default write deny.
	FloorOutsideWriteRoots FloorLayer = "outside_write_roots"
	// FloorBaseline protects read-only roots and the host config ancestor.
	// A validated reviewed root or managed workspace may override it.
	FloorBaseline FloorLayer = "baseline"
	// FloorProtected protects key and credential stores. Only an exact
	// protected-path transaction may override it.
	FloorProtected FloorLayer = "protected"
	// FloorAgentPolicy requires an invocation-specific approval naming the
	// trust-surface file.
	FloorAgentPolicy FloorLayer = "agent_policy"
	// FloorControlPlane protects the launcher, the host state tree, raw devices,
	// and the terminals of other programs.
	FloorControlPlane FloorLayer = "control_plane"
	// FloorRecoveryStore protects what the host keeps to restore a project.
	FloorRecoveryStore FloorLayer = "recovery_store"
	// FloorReadConfigured holds per-action and operator read exclusions.
	FloorReadConfigured FloorLayer = "read_configured"
	// FloorReadKeyMaterial holds the key-material read floor.
	FloorReadKeyMaterial FloorLayer = "read_key_material"
	// FloorReadCredentialStore holds the host OS credential store read floor.
	FloorReadCredentialStore FloorLayer = "os_credential_store"
	// FloorReadControlPlane holds the read floor of the host state tree and of
	// the terminals of other programs.
	FloorReadControlPlane FloorLayer = "read_control_plane"
	// FloorPersonalPlace holds what the person's own folders contain. Names,
	// sizes and dates stay visible on macOS.
	FloorPersonalPlace FloorLayer = "personal_place"
	// FloorPathRule holds the person's path rules that deny.
	FloorPathRule FloorLayer = "path_rule"
	// FloorProjectRule holds the project's own rule that forbids changing its
	// files.
	FloorProjectRule FloorLayer = "project_rule"
	// FloorPathRuleRead and FloorPathRuleWrite hold the person's path rules that
	// ask, for reading and for writing.
	FloorPathRuleRead  FloorLayer = "path_rule_read"
	FloorPathRuleWrite FloorLayer = "path_rule_write"
)

// FloorGrant is how a recovery names the authority it requests.
type FloorGrant string

const (
	// GrantExactPath asks for the path itself.
	GrantExactPath FloorGrant = "exact_path"
)

// FloorRecovery is the declared route from a floor deny to an ask. A layer
// with no capability is system-terminal.
type FloorRecovery struct {
	// Capability is the capability_request field whose declaration asks.
	Capability string
	Grant      FloorGrant
}

// Terminal reports a layer that no approval can open.
func (r FloorRecovery) Terminal() bool { return r.Capability == "" }

// Recovery returns the route from this layer's deny to an ask.
func (l FloorLayer) Recovery() FloorRecovery {
	switch l {
	case FloorOutsideWriteRoots, FloorBaseline, FloorProtected, FloorAgentPolicy, FloorPathRuleWrite:
		return FloorRecovery{Capability: "write_root", Grant: GrantExactPath}
	case FloorReadConfigured, FloorReadKeyMaterial, FloorPathRuleRead, FloorPersonalPlace:
		return FloorRecovery{Capability: "read_path", Grant: GrantExactPath}
	case FloorReadCredentialStore:
		return FloorRecovery{Capability: "credential_store", Grant: GrantExactPath}
	default:
		return FloorRecovery{}
	}
}

// GrantPath is the path a recovery names for a denied path (D22: the refused path itself).
func (r FloorRecovery) GrantPath(path string, _ ...string) string {
	return path
}

// FloorVerdict is the applied boundary's answer for one path.
type FloorVerdict struct {
	Allowed bool
	// Layer names the deny that decided a refused path.
	Layer FloorLayer
	// PathRule is the person's path rule that decided, as they wrote it.
	PathRule string
	// ProjectRule is the project's own rule that decided.
	ProjectRule *pathrule.Rule
}

type fsOperation int

const (
	opRead fsOperation = iota
	opReadMetadata
	// opReadData reads what a file or folder holds, and not its attributes.
	opReadData
	opWrite
	opWriteData
	opUnlink
	// opCreate decides what may newly take a name. Writing there is opWrite's.
	opCreate
	// opStart starts a program from a file.
	opStart
)

func (op fsOperation) sbpl() string {
	switch op {
	case opRead:
		return "file-read*"
	case opReadMetadata:
		return "file-read-metadata"
	case opReadData:
		return "file-read-data"
	case opWriteData:
		return "file-write-data"
	case opUnlink:
		return "file-write-unlink"
	case opCreate:
		return fileWriteCreateOperation
	case opStart:
		return "process-exec*"
	default:
		return "file-write*"
	}
}

// fsMatch is one SBPL path filter. Deny filters carry the layer they protect.
type fsMatch struct {
	literal string
	subpath string
	regex   string
	except  []string
	// exceptEntries are left out of regex or subpath without what lies below them.
	exceptEntries []string
	// exceptRegex is left out of regex with everything it covers.
	exceptRegex string
	// extension narrows regex to the files macOS has marked with it for the
	// process that asks.
	extension string
	layer     FloorLayer
	// newFolder leaves an opCreate denial open to a new folder, which leads to
	// an approved path below it.
	newFolder bool
	// byName holds an opUnlink entry without a mount of its own on Linux, so
	// that files can still be renamed into the folder.
	byName bool
}

// fsRule is one SBPL filesystem block; later blocks override earlier ones.
type fsRule struct {
	controlPlaneWrite bool
	writeOnly         bool
	op                fsOperation
	allow             bool
	// everywhere matches every path, rendering an unfiltered block.
	everywhere bool
	matches    []fsMatch
}

// FilesystemRules is the ordered filesystem policy the profile renders. The
// same list answers host verdicts, so the two cannot disagree.
type FilesystemRules struct {
	rules    []fsRule
	patterns map[string]*regexp.Regexp
	// roots are the invocation's project roots, which agent-policy grants
	// resolve against.
	roots []string
	view  ViewBoundary
	// pathRules are the person's path rules. They hold over every allow.
	pathRules []heldPathRule
	// staging is the host's own folder for this action. The person decides
	// nothing in it, so a refusal there leads to no question and no request.
	staging string
}

func (r *FilesystemRules) add(rule fsRule) {
	if !rule.everywhere && len(rule.matches) == 0 {
		return
	}
	r.rules = append(r.rules, rule)
}

func subpathMatches(paths []string, layer FloorLayer) []fsMatch {
	out := make([]fsMatch, 0, len(paths))
	for _, p := range paths {
		out = append(out, fsMatch{subpath: p, layer: layer})
	}
	return out
}

func literalMatches(paths []string, layer FloorLayer) []fsMatch {
	out := make([]fsMatch, 0, len(paths))
	for _, p := range paths {
		out = append(out, fsMatch{literal: p, layer: layer})
	}
	return out
}

// render writes the rules; deny carries each deny block's report modifier, and
// denyDir carries the directory-creation modifier for file-write-create twins.
func (r FilesystemRules) render(b *strings.Builder, deny, denyDir string) {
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
			m.render(b, "  ")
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
					m.render(b, "      ")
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
				matches[0].render(b, "    ")
			} else {
				b.WriteString("    (require-any\n")
				for _, m := range matches {
					m.render(b, "      ")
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
		m.render(b, "    ")
		b.WriteString("  )\n  " + strings.TrimSpace(modifier) + "\n)\n")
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

func (m fsMatch) render(b *strings.Builder, indent string) {
	switch {
	case m.literal != "":
		b.WriteString(indent + "(literal " + sbplString(m.literal) + ")\n")
	case m.extension != "":
		b.WriteString(indent + "(require-all\n" + indent + "  (regex " + sbplString(m.regex) + ")\n")
		b.WriteString(indent + "  (extension " + sbplString(m.extension) + ")\n" + indent + ")\n")
	case m.regex != "" && m.subpath != "":
		b.WriteString(indent + "(require-all\n" + indent + "  (subpath " + sbplString(m.subpath) + ")\n")
		b.WriteString(indent + "  (regex " + sbplString(m.regex) + ")\n" + indent + ")\n")
	case m.regex != "" && len(m.except)+len(m.exceptEntries) > 0 || m.regex != "" && m.exceptRegex != "":
		b.WriteString(indent + "(require-all\n" + indent + "  (regex " + sbplString(m.regex) + ")\n")
		for _, path := range m.except {
			b.WriteString(indent + "  (require-not (subpath " + sbplString(path) + "))\n")
		}
		for _, path := range m.exceptEntries {
			b.WriteString(indent + "  (require-not (literal " + sbplString(path) + "))\n")
		}
		if m.exceptRegex != "" {
			b.WriteString(indent + "  (require-not (regex " + sbplString(m.exceptRegex) + "))\n")
		}
		b.WriteString(indent + ")\n")
	case m.regex != "":
		b.WriteString(indent + "(regex " + sbplString(m.regex) + ")\n")
	case len(m.except)+len(m.exceptEntries) == 0:
		if strings.TrimSpace(m.subpath) == "" {
			return
		}
		b.WriteString(indent + "(subpath " + sbplString(m.subpath) + ")\n")
	default:
		if strings.TrimSpace(m.subpath) == "" {
			return
		}
		b.WriteString(indent + "(require-all\n" + indent + "  (subpath " + sbplString(m.subpath) + ")\n")
		for _, path := range m.except {
			if strings.TrimSpace(path) == "" {
				continue
			}
			b.WriteString(indent + "  (require-not (subpath " + sbplString(path) + "))\n")
		}
		for _, path := range m.exceptEntries {
			b.WriteString(indent + "  (require-not (literal " + sbplString(path) + "))\n")
		}
		b.WriteString(indent + ")\n")
	}
}

// Verdict answers whether the boundary permits access to path, reading the
// rules in profile order so the last matching block decides.
func (r FilesystemRules) Verdict(access FilesystemAccess, path string) FloorVerdict {
	return r.verdict(access, path, "file-write-data")
}

func (r FilesystemRules) verdict(access FilesystemAccess, path, operation string) FloorVerdict {
	if strings.TrimSpace(path) == "" {
		return FloorVerdict{Allowed: true}
	}
	path = fspath.CanonicalPath(path)
	if path == "" || !filepath.IsAbs(path) {
		return FloorVerdict{Allowed: true}
	}
	op := opRead
	verdict := FloorVerdict{Allowed: true}
	if access == AccessWrite {
		op = opWrite
		verdict = FloorVerdict{Layer: FloorOutsideWriteRoots}
	}
	for _, rule := range r.rules {
		matchUnlink := operation == "file-write-unlink" && rule.op == opUnlink
		matchWriteData := access == AccessWrite && operation == "file-write-data" && rule.op == opWriteData
		matchReadData := access == AccessRead && operation != opReadMetadata.sbpl() && rule.op == opReadData
		if rule.op != op && !matchUnlink && !matchWriteData && !matchReadData {
			continue
		}
		if rule.everywhere {
			verdict = FloorVerdict{Allowed: rule.allow}
			continue
		}
		for _, m := range rule.matches {
			if !r.matches(m, path) {
				continue
			}
			if rule.allow {
				verdict = FloorVerdict{Allowed: true}
			} else {
				verdict = FloorVerdict{Layer: m.layer}
			}
			break
		}
	}
	if held, ok := r.heldBy(access, path); ok {
		return held
	}
	return verdict
}

// grantAdmits reports whether approving grantPath for (access, layer) would
// actually let (access, target, operation) through these rules on the next run.
// One-use generated paths and places that stay closed after the grant return false.
func (r FilesystemRules) grantAdmits(access FilesystemAccess, layer FloorLayer, grantPath, target, operation string) bool {
	if grantPath == "" || IsOneUseTempPath(target) || IsOneUseTempPath(grantPath) {
		return false
	}
	grantCanon := fspath.CanonicalPath(grantPath)
	if grantCanon == "" || !filepath.IsAbs(grantCanon) {
		return false
	}
	sim := r
	sim.rules = slices.Clone(r.rules)
	switch access {
	case AccessWrite:
		switch layer {
		case FloorOutsideWriteRoots, FloorBaseline:
			if refused, _ := GrantedWriteRootRefused(grantCanon, ""); refused {
				return false
			}
			sim.insertAllowBefore(fsRule{op: opWrite, allow: true, matches: []fsMatch{{subpath: grantCanon}}},
				FloorProtected, FloorAgentPolicy, FloorControlPlane, FloorRecoveryStore)
		case FloorProtected:
			sim.insertAllowBefore(fsRule{op: opWrite, allow: true, matches: []fsMatch{{literal: grantCanon}}},
				FloorAgentPolicy, FloorControlPlane, FloorRecoveryStore)
		case FloorAgentPolicy:
			sim.insertAllowBefore(fsRule{op: opWrite, allow: true, matches: []fsMatch{{literal: grantCanon}}},
				FloorControlPlane, FloorRecoveryStore)
		case FloorPathRuleWrite:
			// A user path ask rule opens on approval unless a terminal layer or
			// project rule still denies the target.
			sim.pathRules = nil
			sim.insertAllowBefore(fsRule{op: opWrite, allow: true, matches: []fsMatch{{literal: grantCanon}}},
				FloorControlPlane, FloorRecoveryStore)
		default:
			return false
		}
	case AccessRead:
		if ControlPlanePathDenied(grantCanon, false, "", "") {
			return false
		}
		switch layer {
		case FloorReadConfigured, FloorReadKeyMaterial:
			sim.rules = append(sim.rules, fsRule{op: opRead, allow: true, matches: []fsMatch{{literal: grantCanon}, {subpath: grantCanon}}})
		case FloorPathRuleRead:
			sim.pathRules = nil
			sim.rules = append(sim.rules, fsRule{op: opRead, allow: true, matches: []fsMatch{{literal: grantCanon}, {subpath: grantCanon}}})
		default:
			return false
		}
	default:
		return false
	}
	return sim.verdict(access, target, operation).Allowed
}

func (r *FilesystemRules) insertAllowBefore(allow fsRule, higherDenies ...FloorLayer) {
	at := len(r.rules)
	for i, rule := range r.rules {
		if rule.allow {
			continue
		}
		for _, m := range rule.matches {
			if slices.Contains(higherDenies, m.layer) {
				at = i
				goto insert
			}
		}
	}
insert:
	r.rules = slices.Insert(r.rules, at, allow)
}

func (r FilesystemRules) matches(m fsMatch, path string) bool {
	switch {
	case m.extension != "":
		// Only the running process holds the mark.
		return false
	case m.literal != "":
		return PathEqual(path, m.literal)
	case m.regex != "":
		return (m.subpath == "" || PathAtOrUnder(path, m.subpath)) && r.patterns[m.regex].MatchString(path)
	default:
		if !PathAtOrUnder(path, m.subpath) {
			return false
		}
		for _, except := range m.except {
			if PathAtOrUnder(path, except) {
				return false
			}
		}
		return !slices.ContainsFunc(m.exceptEntries, func(entry string) bool { return PathEqual(path, entry) })
	}
}

// maxSBPLStringBytes is the longest string literal the seatbelt profile reader
// accepts, counted after unescaping; a longer one fails the whole profile.
const maxSBPLStringBytes = 1023

// checkStringLengths refuses a filter the profile reader could not read, so
// the failure names the filter instead of surfacing from sandbox_init.
func (r FilesystemRules) checkStringLengths() error {
	for _, rule := range r.rules {
		for _, m := range rule.matches {
			for _, s := range slices.Concat([]string{m.literal, m.subpath, m.regex, m.exceptRegex}, m.except, m.exceptEntries) {
				if len(s) > maxSBPLStringBytes {
					return fmt.Errorf("confine: filesystem rule %.64q... is %d bytes; the profile reader accepts at most %d",
						s, len(s), maxSBPLStringBytes)
				}
			}
		}
	}
	return nil
}

// compilePatterns prepares regex filters for host verdicts. A filter Go cannot
// compile is refused, since the verdict could not answer what the kernel enforces.
func (r *FilesystemRules) compilePatterns() error {
	r.patterns = map[string]*regexp.Regexp{}
	for _, rule := range r.rules {
		for _, m := range rule.matches {
			if m.regex == "" {
				continue
			}
			if _, ok := r.patterns[m.regex]; ok {
				continue
			}
			pattern, err := regexp.Compile(m.regex)
			if err != nil {
				return fmt.Errorf("confine: filesystem rule %q: %w", m.regex, err)
			}
			r.patterns[m.regex] = pattern
		}
	}
	return nil
}

// macOS keeps the terminals of every window and program of a user in one
// directory, each open to all of the user's programs.
const (
	terminalPattern = "^/dev/ttys"
	// allocatedTerminal marks a terminal for the process that allocated it and
	// the processes that one starts.
	allocatedTerminal = "com.apple.sandbox.pty"
)

// addTerminalRules lets a command open the terminal it was given and those it
// allocates. Every other one belongs to another program or to the person, who
// would see what is written to it and whose typing could be read from it, so
// no grant opens it.
func addTerminalRules(rules *FilesystemRules, given string) {
	own := []fsMatch{{regex: terminalPattern, extension: allocatedTerminal}}
	if given != "" {
		own = append(own, fsMatch{literal: given})
	}
	rules.add(fsRule{op: opRead, matches: []fsMatch{{regex: terminalPattern, layer: FloorReadControlPlane}}})
	rules.add(fsRule{op: opRead, allow: true, matches: own})
	// Finding the name of a held terminal looks through all of them.
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: []fsMatch{{regex: terminalPattern}}})
	rules.add(fsRule{op: opWrite, matches: []fsMatch{{regex: terminalPattern, layer: FloorControlPlane}}})
	rules.add(fsRule{op: opWrite, allow: true, matches: own})
}
