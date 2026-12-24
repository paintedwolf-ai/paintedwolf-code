// Package detectionpack matches declarative approval-overlay rules.
package detectionpack

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
)

// Level is a rule severity.
type Level string

const (
	LevelInformational Level = "informational"
	LevelLow           Level = "low"
	LevelMedium        Level = "medium"
	LevelHigh          Level = "high"
	LevelCritical      Level = "critical"
)

// Escalates reports whether a severity requires review under posture. A
// posture that bypassed parsing reads as strict, so it can only add asks.
func Escalates(level Level, posture gate.Posture) bool {
	switch posture {
	case gate.PostureLight:
		return level == LevelCritical
	case gate.PostureBalanced:
		return level == LevelHigh || level == LevelCritical
	default:
		return level == LevelMedium || level == LevelHigh || level == LevelCritical
	}
}

// LogSource selects which event shape a rule matches against.
type LogSource string

const (
	SourceToolExec       LogSource = "tool_exec"
	SourceEgressObserved LogSource = "egress_observed"
)

// Event is the synthetic tool-execution record rules match against.
type Event struct {
	Tool                  string
	Image                 []string // one entry per stage, wrapper-resolved; any-element match
	CommandLine           string   // this process only — each line and pipe stage is its own event
	PipelineCommandLine   string   // the whole connected pipeline this process belongs to
	Argv                  []string
	ApiAction             []string // host-derived "<service>:<op>" identities
	ActionEffect          []string
	TargetScope           []string
	PrincipalScope        []string
	CredentialPersistence []string
	BulkAction            string // "true" | "false" | "unknown" | ""
	AmountPresent         string
	TargetPresent         string
	ProjectDir            string
	Contained             string // "true" | "false"
	EgressMode            string // "deny" | "proxy" | "direct_ip"
	SessionID             string
	ActionID              string
	FSJailed              string
	RootsDigest           string
	LoopbackAccess        string // "true" when direct localhost authority applies
	DirectIP              string
	Visibility            string
	DeclaredDestination   []string
	ToolArg               []string // "name=value" per short scalar argument
	TargetFile            []string // paths the action names
	WrittenFile           []string // the named paths it writes, replaces, removes or changes the mode of
	// EffectReach is host-derived: local | remote | unproven. Empty observation
	// projects as unproven so an unset producer fails toward asking.
	EffectReach     string
	executionGroups []Event
	SocketFacts
}

// SocketFacts are the sockets an action may reach. The lists are parallel: one
// index is one socket.
type SocketFacts struct {
	SocketCount        string
	SocketCapability   string
	SocketApprovedPath []string
	SocketResolvedPath []string
	SocketScope        []string
	SocketGrantState   []string
	EffectiveAuthority []string
}

func projectSockets(sockets []SocketObservation) SocketFacts {
	var facts SocketFacts
	for _, socket := range canonicalSockets(sockets, 8) {
		facts.SocketApprovedPath = append(facts.SocketApprovedPath, socket.ApprovedPath)
		facts.SocketResolvedPath = append(facts.SocketResolvedPath, socket.ResolvedPath)
		facts.SocketScope = append(facts.SocketScope, socket.Scope)
		facts.SocketGrantState = append(facts.SocketGrantState, socket.GrantState)
		facts.EffectiveAuthority = append(facts.EffectiveAuthority, socket.EffectiveAuthority)
	}
	facts.SocketCount = intString(len(facts.SocketApprovedPath))
	facts.SocketCapability = socketCapability(facts.SocketScope)
	return facts
}

// Bounds for the tool-argument projection that gives argv-less tools something to
// match on.
const (
	maxToolArgs     = 32
	maxToolArgBytes = 256
	maxToolArgDepth = 3
)

// ActionObservation is the host-derived input to a tool execution event.
type ActionObservation struct {
	BoundStages                                        []toolcontract.ExecutionStage
	Tool, CommandLine, ProjectDir, SessionID, ActionID string
	Image, Argv, APIActions                            []string
	ActionEffects, TargetScopes                        []string
	PrincipalScopes, CredentialPersistence             []string
	BulkAction, AmountPresent, TargetPresent           string
	Boundary                                           hitl.Contained
	Sockets                                            []SocketObservation
	Visibility                                         string
	DeclaredDestinations                               []string
	ToolArgs                                           []string
	// TargetFiles and WrittenFiles are never cut short: a rule that did not see
	// one of the paths would let that change through in silence.
	TargetFiles, WrittenFiles []string
	EffectReach               string
	// ProcessEffectReach is indexed like the process events, so one stage's
	// local proof never covers a neighboring process.
	ProcessEffectReach []string
	// Plan is the executor's resolved argv, one entry of stage lines per
	// execution group; it splits processes instead of CommandLine. Empty for pty keystrokes.
	Plan [][]string
}

// SocketObservation is one parallel, host-resolved exact socket record.
type SocketObservation struct {
	ApprovedPath, ResolvedPath, Scope, GrantState, EffectiveAuthority string
}

// EgressEvent is one proxied outbound connection.
type EgressEvent struct {
	DestinationHostname string
	DestinationPort     string
	DestinationIP       string
	Transport           string
	Image               []string // semantic tool and wrapper-resolved command images
	Initiated           string   // always "true"
	SessionID           string
	ActionID            string
	Origin              string
	DecisionStage       string
	RequestMethod       string
	RequestPath         string
}

// EgressObservation is one canonical broker-recorded destination observation.
// Host, port, and transport are normalized before this package receives them.
type EgressObservation struct {
	DestinationHostname string
	DestinationPort     uint16
	DestinationIP       string
	Transport           string
	Image               []string
	SessionID           string
	ActionID            string
	Origin              string
	DecisionStage       string
	RequestMethod       string
	RequestPath         string
}

// Match cites the rule that fired.
type Match struct {
	PackID    string
	RuleID    string
	RuleTitle string
	Level     Level
	// Effect flags determine gating; Level controls presentation severity.
	External      bool
	Local         bool
	Unrecoverable bool
	// MintsCredential marks a call whose output carries a freshly issued
	// credential. It raises no card; it tells the host to treat the result as
	// provenance evidence, the same class as a credential container's contents.
	MintsCredential bool
	// Untagged matches require review.
	Tagged bool
}

// Effect tags classify where a matched action lands.
const (
	TagEffectExternal = "lycaon.effect.external"
	// TagEffectLocal marks an effect on the local machine.
	TagEffectLocal         = "lycaon.effect.local"
	TagEffectUnrecoverable = "lycaon.effect.unrecoverable"
	// TagEffectMintsCredential marks a call that issues a credential in its
	// output. Shape rules need their keyword within a few dozen characters of a
	// value, which a minted token is printed far from.
	TagEffectMintsCredential = "lycaon.effect.mints_credential"
)

// Effect is a rule's declared effect class.
type Effect struct {
	External        bool
	Local           bool
	Unrecoverable   bool
	MintsCredential bool
	// Untagged effects require review.
	Tagged bool
}

// EffectFromTags reads the declared effect class off a rule's tags.
func EffectFromTags(tags []string) Effect {
	var effect Effect
	for _, tag := range tags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case TagEffectExternal:
			effect.External, effect.Tagged = true, true
		case TagEffectLocal:
			effect.Local, effect.Tagged = true, true
		case TagEffectUnrecoverable:
			effect.Unrecoverable, effect.Tagged = true, true
		case TagEffectMintsCredential:
			effect.MintsCredential, effect.Tagged = true, true
		}
	}
	return effect
}

// NormalizeCommandLine collapses whitespace, trims, and pads with one leading and
// one trailing space so rules can use space-delimited tokens like " rm ".
func NormalizeCommandLine(raw string) string {
	joined := strings.Join(strings.Fields(raw), " ")
	if joined == "" {
		return ""
	}
	return " " + joined + " "
}

// SplitArgv returns shell-ish tokens across every stage of the command.
func SplitArgv(raw string) []string {
	normalized := strings.Join(strings.Fields(raw), " ")
	if normalized == "" {
		return nil
	}
	tokens := commandsurface.TokenizeShell(normalized)
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if commandsurface.IsShellOperator(tok) {
			continue
		}
		out = append(out, stripQuotes(tok))
	}
	return out
}

// ApiActionFromArgv returns a recognized service operation.
func ApiActionFromArgv(image string, argv []string) string {
	if image != "aws" {
		return ""
	}
	positionals := awsCommandPositionals(argv[1:])
	if len(positionals) < 2 {
		return ""
	}
	return strings.ToLower(positionals[0] + ":" + positionals[1])
}

var awsGlobalOptionsWithValue = map[string]struct{}{
	"--ca-bundle": {}, "--cli-binary-format": {}, "--cli-connect-timeout": {},
	"--cli-read-timeout": {}, "--color": {}, "--endpoint-url": {}, "--output": {},
	"--profile": {}, "--query": {}, "--region": {},
}

var awsGlobalFlags = map[string]struct{}{
	"--cli-auto-prompt": {}, "--debug": {}, "--no-cli-auto-prompt": {},
	"--no-cli-pager": {}, "--no-paginate": {}, "--no-sign-request": {},
	"--no-verify-ssl": {}, "--version": {},
}

func awsCommandPositionals(args []string) []string {
	for len(args) > 0 {
		tok := strings.ToLower(args[0])
		if tok == "--" {
			args = args[1:]
			break
		}
		if !strings.HasPrefix(tok, "-") {
			break
		}
		name := tok
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
			if _, ok := awsGlobalOptionsWithValue[name]; ok {
				args = args[1:]
				continue
			}
		}
		if _, ok := awsGlobalFlags[name]; ok {
			args = args[1:]
			continue
		}
		if _, ok := awsGlobalOptionsWithValue[name]; ok && len(args) > 1 {
			args = args[2:]
			continue
		}
		return nil
	}
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return nil
	}
	return []string{args[0], args[1]}
}

func newCommandEvent(
	tool, rawCommand, projectDir string, contained bool, egressMode, sessionID string, processes []commandProcess,
) Event {
	ev := newCommandEventFields(tool, rawCommand, projectDir, contained, egressMode, sessionID)
	ev.PipelineCommandLine = ev.CommandLine
	groups := make([]Event, 0, len(processes))
	for _, process := range processes {
		group := newCommandEventFields(tool, process.commandLine, projectDir, contained, egressMode, sessionID)
		group.PipelineCommandLine = process.pipelineLine
		if process.argv != nil {
			group.applyBoundArgv(process.argv)
		}
		groups = append(groups, group)
	}
	switch {
	case len(groups) == 1 && processes[0].argv != nil:
		return groups[0]
	case len(groups) > 1:
		ev.executionGroups = groups
	}
	return ev
}

// applyBoundArgv takes program identity from decoded argv instead of text.
func (ev *Event) applyBoundArgv(argv []string) {
	ev.Argv, ev.Image, ev.ApiAction = append([]string(nil), argv...), nil, nil
	resolved := resolveBoundStage(argv)
	if resolved.image != "" {
		ev.Image = []string{resolved.image}
	}
	if action := ApiActionFromArgv(resolved.image, resolved.argv); action != "" {
		ev.ApiAction = []string{action}
	}
}

// commandProcess is one process the rules judge.
type commandProcess struct {
	argv         []string // decoded words; nil when only text exists
	commandLine  string
	pipelineLine string
	directory    string // empty when the text moves it
	actionID     string
}

// observedProcesses is the one process projection for matching and effect
// reach, so reach index i describes event i.
func observedProcesses(stages []toolcontract.ExecutionStage, rawCommand string, plan [][]string, directory string) []commandProcess {
	if len(stages) > 0 {
		return boundProcesses(stages)
	}
	if len(plan) > 0 {
		return expandInlineShellScripts(plannedProcesses(plan, directory), 0)
	}
	return expandInlineShellScripts(textProcesses(rawCommand, directory), 0)
}

// maxInlineShellDepth bounds recursive inline scripts.
const maxInlineShellDepth = 3

// expandInlineShellScripts appends processes started by inline scripts. The
// wrapper stays in the list, so the projection only ever adds events and the
// per-stage reach at index i keeps describing the event at index i.
func expandInlineShellScripts(processes []commandProcess, depth int) []commandProcess {
	if depth >= maxInlineShellDepth {
		return processes
	}
	out := make([]commandProcess, 0, len(processes))
	for _, process := range processes {
		out = append(out, process)
		stages := resolveStages(process.commandLine)
		if len(stages) != 1 {
			continue
		}
		if script, ok := inlineShellScript(stages[0]); ok {
			out = append(out, expandInlineShellScripts(textProcesses(script, process.directory), depth+1)...)
		}
	}
	return out
}

// shellInterpreters are the supported inline-script interpreters.
var shellInterpreters = map[string]struct{}{
	"sh": {}, "bash": {}, "zsh": {}, "dash": {}, "ksh": {}, "ash": {}, "fish": {},
}

// inlineShellScript returns the script selected by a short `-c` option.
func inlineShellScript(stage resolvedStage) (string, bool) {
	if _, ok := shellInterpreters[stage.image]; !ok {
		return "", false
	}
	argv := stage.argv
	for i := 1; i < len(argv); i++ {
		token := argv[i]
		switch {
		case token == "--":
			continue
		case !strings.HasPrefix(token, "-"):
			// A script path does not expose the commands it runs.
			return "", false
		case !shellInlineFlag(token):
			continue
		case i+1 < len(argv):
			return argv[i+1], true
		default:
			return "", false
		}
	}
	return "", false
}

// shellInlineFlag reports whether a short-option bundle includes `c`.
func shellInlineFlag(token string) bool {
	if !strings.HasPrefix(token, "-") || strings.HasPrefix(token, "--") {
		return false
	}
	return strings.ContainsRune(token[1:], 'c')
}

// plannedProcesses projects the executor's resolved lines, one per process.
func plannedProcesses(plan [][]string, directory string) []commandProcess {
	var out []commandProcess
	for _, group := range plan {
		pipelineLine := NormalizeCommandLine(strings.Join(group, " | "))
		for _, stage := range group {
			out = append(out, commandProcess{commandLine: stage, pipelineLine: pipelineLine, directory: directory})
		}
	}
	return out
}

// textProcesses splits command text that nothing has resolved yet. A command
// that changes the directory leaves the place of every process unknown.
func textProcesses(text, directory string) []commandProcess {
	var out []commandProcess
	moves := false
	for _, line := range commandsurface.SplitCommandLines(text) {
		for _, pipeline := range commandsurface.SplitExecutionGroups(line) {
			pipelineLine := NormalizeCommandLine(strings.Join(pipeline, " "))
			for _, stage := range commandsurface.SplitPipelineStages(pipeline) {
				out = append(out, commandProcess{
					commandLine: strings.Join(stage, " "), pipelineLine: pipelineLine, directory: directory,
				})
				_, navigates := navigationImages[resolveOneStage(stage).image]
				moves = moves || navigates
			}
		}
	}
	if moves {
		for i := range out {
			out[i].directory = ""
		}
	}
	return out
}

func newCommandEventFields(tool, rawCommand, projectDir string, contained bool, egressMode, sessionID string) Event {
	containedStr := "false"
	if contained {
		containedStr = "true"
	}
	stages := resolveStages(rawCommand)
	images := make([]string, 0, len(stages))
	actions := make([]string, 0, len(stages))
	for _, st := range stages {
		if st.image != "" {
			images = append(images, st.image)
		}
		if action := ApiActionFromArgv(st.image, st.argv); action != "" {
			actions = append(actions, action)
		}
	}
	return Event{
		Tool:        tool,
		Image:       images,
		CommandLine: NormalizeCommandLine(rawCommand),
		Argv:        SplitArgv(rawCommand),
		ApiAction:   actions,
		ProjectDir:  projectDir,
		Contained:   containedStr,
		EgressMode:  egressMode,
		SessionID:   sessionID,
	}
}

// NewEvent builds the complete capability-aware execution event from one
// canonical host observation.
func NewEvent(in ActionObservation) Event {
	processes := observedProcesses(in.BoundStages, in.CommandLine, in.Plan, in.ProjectDir)
	ev := newCommandEvent(
		in.Tool,
		in.CommandLine,
		in.ProjectDir,
		in.Boundary.FSJailed && !in.Boundary.DirectIP && len(in.Sockets) == 0,
		in.Boundary.Egress,
		in.SessionID,
		processes,
	)
	if in.CommandLine == "" && len(in.BoundStages) == 0 {
		if imgs := canonicalBounded(in.Image, 32); len(imgs) > 0 {
			ev.Image = imgs
		}
		if argv := canonicalBounded(in.Argv, 256); len(argv) > 0 {
			ev.Argv = argv
		}
	}
	applyObservationFields(&ev, in.forProcess(processes, 0, len(processes) == 1))
	for i := range ev.executionGroups {
		applyObservationFields(&ev.executionGroups[i], in.forProcess(processes, i, true))
	}
	return ev
}

// forProcess narrows the observation to the process an event describes.
func (in ActionObservation) forProcess(processes []commandProcess, index int, narrow bool) ActionObservation {
	if !narrow {
		return in
	}
	if id := processes[index].actionID; id != "" {
		in.ActionID = id
	}
	if len(in.ProcessEffectReach) > 0 {
		in.EffectReach = ""
		if index < len(in.ProcessEffectReach) {
			in.EffectReach = in.ProcessEffectReach[index]
		}
	}
	return in
}

func applyObservationFields(ev *Event, in ActionObservation) {
	if ev == nil {
		return
	}
	if mapped := canonicalBounded(in.APIActions, 64); len(mapped) > 0 {
		ev.ApiAction = mapped
	}
	ev.ActionEffect = ProjectConsequenceEnums("ActionEffect", in.ActionEffects, 32)
	ev.TargetScope = ProjectConsequenceEnums("TargetScope", in.TargetScopes, 16)
	ev.PrincipalScope = ProjectConsequenceEnums("PrincipalScope", in.PrincipalScopes, 16)
	ev.CredentialPersistence = ProjectConsequenceEnums("CredentialPersistence", in.CredentialPersistence, 8)
	ev.BulkAction = ProjectPresence(in.BulkAction)
	ev.AmountPresent = ProjectPresence(in.AmountPresent)
	ev.TargetPresent = ProjectPresence(in.TargetPresent)
	ev.ActionID = strings.TrimSpace(in.ActionID)
	ev.FSJailed = boolString(in.Boundary.FSJailed)
	ev.RootsDigest = rootsDigest(in.Boundary.Roots)
	ev.LoopbackAccess = boolString(in.Boundary.LoopbackAccess)
	ev.SocketFacts = projectSockets(in.Sockets)
	ev.DirectIP = boolString(in.Boundary.DirectIP)
	ev.Visibility = strings.TrimSpace(in.Visibility)
	ev.DeclaredDestination = canonicalBounded(in.DeclaredDestinations, 32)
	ev.ToolArg = canonicalBounded(in.ToolArgs, maxToolArgs)
	ev.TargetFile = canonicalBounded(homeRelativePaths(in.TargetFiles), len(in.TargetFiles))
	ev.WrittenFile = canonicalBounded(homeRelativePaths(in.WrittenFiles), len(in.WrittenFiles))
	ev.EffectReach = ProjectEffectReach(in.EffectReach)
}

// projectToolArgs flattens structured tool arguments into bounded key-value strings for rule matching.
func projectToolArgs(args map[string]any) []string {
	out := make([]string, 0, maxToolArgs)
	var walk func(prefix string, value any, depth int)
	walk = func(prefix string, value any, depth int) {
		if len(out) >= maxToolArgs || depth > maxToolArgDepth {
			return
		}
		switch t := value.(type) {
		case string:
			if len(t) <= maxToolArgBytes {
				out = append(out, prefix+"="+t)
			}
		case bool:
			out = append(out, prefix+"="+boolString(t))
		case float64:
			out = append(out, prefix+"="+strconv.FormatFloat(t, 'f', -1, 64))
		case int:
			out = append(out, prefix+"="+intString(t))
		case []any:
			for _, item := range t {
				walk(prefix, item, depth+1)
			}
		case map[string]any:
			for _, key := range sortedKeys(t) {
				walk(prefix+"."+key, t[key], depth+1)
			}
		}
	}
	for _, key := range sortedKeys(args) {
		walk(key, args[key], 1)
	}
	return canonicalBounded(out, maxToolArgs)
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func socketCapability(scopes []string) string {
	best := "none"
	for i, scope := range scopes {
		if i == 0 || confine.SocketScope(scope).BroaderThan(confine.SocketScope(best)) {
			best = scope
		}
	}
	return best
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func intString(v int) string {
	return fmt.Sprintf("%d", v)
}

func rootsDigest(roots []string) string {
	canonical := canonicalBounded(roots, 64)
	if len(canonical) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(canonical, "\x00")))
	return hex.EncodeToString(sum[:])
}

func canonicalBounded(values []string, limit int) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func canonicalSockets(values []SocketObservation, limit int) []SocketObservation {
	byKey := make(map[string]SocketObservation, len(values))
	for _, value := range values {
		value.ApprovedPath = strings.TrimSpace(value.ApprovedPath)
		value.ResolvedPath = strings.TrimSpace(value.ResolvedPath)
		value.Scope = strings.TrimSpace(value.Scope)
		value.GrantState = strings.TrimSpace(value.GrantState)
		value.EffectiveAuthority = strings.TrimSpace(value.EffectiveAuthority)
		if value.ApprovedPath == "" || value.ResolvedPath == "" {
			continue
		}
		byKey[value.ApprovedPath+"\x00"+value.ResolvedPath] = value
	}
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys = keys[:limit]
	}
	out := make([]SocketObservation, 0, len(keys))
	for _, key := range keys {
		out = append(out, byKey[key])
	}
	return out
}

// NewEgressEvent builds an event from a broker-normalized observation.
func NewEgressEvent(in EgressObservation) EgressEvent {
	port := ""
	if in.DestinationPort > 0 {
		port = intString(int(in.DestinationPort))
	}
	return EgressEvent{
		DestinationHostname: strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in.DestinationHostname)), "."),
		DestinationPort:     port,
		DestinationIP:       strings.TrimSpace(in.DestinationIP),
		Transport:           strings.TrimSpace(in.Transport),
		Image:               canonicalBounded(in.Image, 32),
		Initiated:           "true",
		SessionID:           strings.TrimSpace(in.SessionID),
		ActionID:            strings.TrimSpace(in.ActionID),
		Origin:              strings.TrimSpace(in.Origin),
		DecisionStage:       strings.TrimSpace(in.DecisionStage),
		RequestMethod:       strings.ToUpper(strings.TrimSpace(in.RequestMethod)),
		RequestPath:         strings.TrimSpace(in.RequestPath),
	}
}

func (ev Event) lookup(field string) (any, bool) {
	get, ok := toolExecFieldValues[field]
	if !ok {
		return nil, false
	}
	return get(ev), true
}

// toolExecFieldValues are the rule-matchable fields of Event and how each is read.
var toolExecFieldValues = map[string]func(Event) any{
	"Tool":                  func(ev Event) any { return ev.Tool },
	"Image":                 func(ev Event) any { return ev.Image },
	"CommandLine":           func(ev Event) any { return ev.CommandLine },
	"PipelineCommandLine":   func(ev Event) any { return ev.PipelineCommandLine },
	"Argv":                  func(ev Event) any { return ev.Argv },
	"ApiAction":             func(ev Event) any { return ev.ApiAction },
	"ActionEffect":          func(ev Event) any { return ev.ActionEffect },
	"TargetScope":           func(ev Event) any { return ev.TargetScope },
	"PrincipalScope":        func(ev Event) any { return ev.PrincipalScope },
	"CredentialPersistence": func(ev Event) any { return ev.CredentialPersistence },
	"BulkAction":            func(ev Event) any { return ev.BulkAction },
	"AmountPresent":         func(ev Event) any { return ev.AmountPresent },
	"TargetPresent":         func(ev Event) any { return ev.TargetPresent },
	"ProjectDir":            func(ev Event) any { return ev.ProjectDir },
	"Contained":             func(ev Event) any { return ev.Contained },
	"EgressMode":            func(ev Event) any { return ev.EgressMode },
	"SessionId":             func(ev Event) any { return ev.SessionID },
	"ActionId":              func(ev Event) any { return ev.ActionID },
	"FSJailed":              func(ev Event) any { return ev.FSJailed },
	"RootsDigest":           func(ev Event) any { return ev.RootsDigest },
	"LoopbackAccess":        func(ev Event) any { return ev.LoopbackAccess },
	"SocketCount":           func(ev Event) any { return ev.SocketCount },
	"SocketCapability":      func(ev Event) any { return ev.SocketCapability },
	"SocketApprovedPath":    func(ev Event) any { return ev.SocketApprovedPath },
	"SocketResolvedPath":    func(ev Event) any { return ev.SocketResolvedPath },
	"SocketScope":           func(ev Event) any { return ev.SocketScope },
	"SocketGrantState":      func(ev Event) any { return ev.SocketGrantState },
	"EffectiveAuthority":    func(ev Event) any { return ev.EffectiveAuthority },
	"DirectIp":              func(ev Event) any { return ev.DirectIP },
	"Visibility":            func(ev Event) any { return ev.Visibility },
	"DeclaredDestination":   func(ev Event) any { return ev.DeclaredDestination },
	"ToolArg":               func(ev Event) any { return ev.ToolArg },
	"TargetFile":            func(ev Event) any { return ev.TargetFile },
	"WrittenFile":           func(ev Event) any { return ev.WrittenFile },
	"EffectReach":           func(ev Event) any { return ev.EffectReach },
}

func (ev EgressEvent) lookup(field string) (any, bool) {
	get, ok := egressFieldValues[field]
	if !ok {
		return nil, false
	}
	return get(ev), true
}

// egressFieldValues are the rule-matchable fields of EgressEvent and how each is read.
var egressFieldValues = map[string]func(EgressEvent) any{
	"DestinationHostname": func(ev EgressEvent) any { return ev.DestinationHostname },
	"DestinationPort":     func(ev EgressEvent) any { return ev.DestinationPort },
	"DestinationIp":       func(ev EgressEvent) any { return ev.DestinationIP },
	"Transport":           func(ev EgressEvent) any { return ev.Transport },
	"Image":               func(ev EgressEvent) any { return ev.Image },
	"Initiated":           func(ev EgressEvent) any { return ev.Initiated },
	"SessionId":           func(ev EgressEvent) any { return ev.SessionID },
	"ActionId":            func(ev EgressEvent) any { return ev.ActionID },
	"Origin":              func(ev EgressEvent) any { return ev.Origin },
	"DecisionStage":       func(ev EgressEvent) any { return ev.DecisionStage },
	"RequestMethod":       func(ev EgressEvent) any { return ev.RequestMethod },
	"RequestPath":         func(ev EgressEvent) any { return ev.RequestPath },
}

var (
	toolExecFields = fieldSet(toolExecFieldValues)
	egressFields   = fieldSet(egressFieldValues)
)

func fieldSet[T any](values map[string]func(T) any) map[string]struct{} {
	out := make(map[string]struct{}, len(values))
	for field := range values {
		out[field] = struct{}{}
	}
	return out
}

func fieldsForSource(src LogSource) map[string]struct{} {
	switch src {
	case SourceToolExec:
		return toolExecFields
	case SourceEgressObserved:
		return egressFields
	default:
		return nil
	}
}

func splitStages(normalized string) [][]string {
	tokens := commandsurface.TokenizeShell(normalized)
	var stages [][]string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			stages = append(stages, cur)
			cur = nil
		}
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if commandsurface.IsStageSeparator(tok) {
			flush()
			continue
		}
		cur = append(cur, tok)
	}
	flush()
	return stages
}

func stripQuotes(tok string) string {
	if len(tok) >= 2 {
		if (tok[0] == '\'' && tok[len(tok)-1] == '\'') || (tok[0] == '"' && tok[len(tok)-1] == '"') {
			return tok[1 : len(tok)-1]
		}
	}
	return tok
}

// homeRelativePaths rewrites paths under the user's home directory to ~/ form,
// so rules name credential stores without a machine-specific home path.
func homeRelativePaths(values []string) []string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return values
	}
	home = filepath.Clean(home)
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		clean := filepath.Clean(trimmed)
		if clean == home {
			out = append(out, "~")
			continue
		}
		if rest, ok := strings.CutPrefix(clean, home+string(filepath.Separator)); ok {
			out = append(out, "~/"+filepath.ToSlash(rest))
			continue
		}
		out = append(out, value)
	}
	return out
}
