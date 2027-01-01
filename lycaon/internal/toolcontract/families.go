package toolcontract

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/nativemanifest"
)

// ResourcePresence reports which live resource handles a session currently has.
type ResourcePresence struct {
	CommandJobs bool
	Terminals   bool
	Pages       bool
	Watches     bool
}

var (
	familyOf        = map[string]string{}
	resourceControl = map[string]bool{}
	// startedControls lists the controls of every resource a launcher starts,
	// and those of the worker that task starts.
	startedControls = map[string][]string{}
)

func init() {
	for id, members := range compiledFamilies {
		for _, member := range members {
			familyOf[member] = id
		}
	}
	for _, controls := range nativemanifest.ExclusiveImplied(compiledResourceImplied) {
		for _, name := range controls {
			resourceControl[name] = true
		}
	}
	for _, fact := range slices.Sorted(maps.Keys(compiledResourceLaunchers)) {
		for _, launcher := range compiledResourceLaunchers[fact] {
			startedControls[launcher] = append(startedControls[launcher], compiledResourceImplied[fact]...)
		}
	}
	startedControls[ToolTask] = append(startedControls[ToolTask], compiledWorkerControls...)
}

// ResourceControl reports a tool that acts only on one kind of live resource,
// such as terminal_send on an open terminal.
func ResourceControl(name string) bool {
	return resourceControl[strings.TrimSpace(name)]
}

// StartsResourceOf reports whether launcher starts a resource control acts on.
func StartsResourceOf(launcher, control string) bool {
	return slices.Contains(startedControls[strings.TrimSpace(launcher)], strings.TrimSpace(control))
}

// IsCatalog reports whether name has a compiled stock contract.
func IsCatalog(name string) bool {
	_, ok := Lookup(strings.TrimSpace(name))
	return ok
}

// WritesDeclaredPaths reports whether a tool writes the paths its own arguments
// name. Any other tool names them to read.
func WritesDeclaredPaths(name string) bool {
	_, ok := compiledMutatesPath[strings.TrimSpace(name)]
	return ok
}

// MutatesContent reports tools whose arguments carry model-authored file content.
func MutatesContent(name string) bool {
	_, ok := compiledMutatesContent[strings.TrimSpace(strings.ToLower(name))]
	return ok
}

// ReviewNameCovers reports whether a saved review rule naming ruleTool covers a
// content change by tool. The operations that changed part of a file are
// retired. A rule for one covers every content change, because the same change
// now runs as another tool.
func ReviewNameCovers(ruleTool, tool string) bool {
	return ruleTool == tool || ClassesOf(ruleTool).Has(ClassPartialFileChange)
}

// FamilyOf returns the control family that contains name.
func FamilyOf(name string) (string, bool) {
	id, ok := familyOf[strings.TrimSpace(name)]
	return id, ok
}

// FamilyMembers returns the tools declared in family, in catalog order.
func FamilyMembers(family string) []string {
	return slices.Clone(compiledFamilies[strings.TrimSpace(family)])
}

// IsOwner reports whether name's compiled contract declares owner.
func IsOwner(name, owner string) bool {
	contract, ok := Lookup(strings.TrimSpace(strings.ToLower(name)))
	return ok && contract.Owner == owner
}

// ToolsByOwner returns every compiled contract name declaring owner, sorted.
func ToolsByOwner(owner string) []string {
	var out []string
	for name, contract := range compiledContracts {
		if contract.Owner == owner {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// ContractNames returns every compiled contract name, sorted.
func ContractNames() []string {
	out := make([]string, 0, len(compiledContracts))
	for name := range compiledContracts {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ExpandFamilies grants every member of a family when any member is listed, and
// a launcher's controls with the launcher.
func ExpandFamilies(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	for _, name := range names {
		add(name)
		for _, control := range startedControls[strings.TrimSpace(name)] {
			add(control)
		}
		if family, ok := FamilyOf(name); ok {
			for _, member := range compiledFamilies[family] {
				add(member)
			}
		}
	}
	return out
}

// Implied returns the control tools required by live resources.
func Implied(presence ResourcePresence) []string {
	var facts []string
	if presence.CommandJobs {
		facts = append(facts, nativemanifest.ResourceFactCommandJobs)
	}
	if presence.Terminals {
		facts = append(facts, nativemanifest.ResourceFactTerminals)
	}
	if presence.Pages {
		facts = append(facts, nativemanifest.ResourceFactPages)
	}
	if presence.Watches {
		facts = append(facts, nativemanifest.ResourceFactWatches)
	}
	var out []string
	seen := map[string]struct{}{}
	for _, fact := range facts {
		for _, member := range compiledResourceImplied[fact] {
			if _, ok := seen[member]; ok {
				continue
			}
			seen[member] = struct{}{}
			out = append(out, member)
		}
	}
	return out
}

// Class is a set of tool classes. tool_classes in native-tools.yaml declares
// every class and its members; codegen emits one Class bit per class.
type Class uint64

// Has reports whether c includes every class in want.
func (c Class) Has(want Class) bool {
	return want != 0 && c&want == want
}

// ClassesOf returns the classes the catalog declares for name. A tool outside
// the catalog is in no class.
func ClassesOf(name string) Class {
	return compiledClasses[strings.TrimSpace(strings.ToLower(name))]
}

// ClassMembers returns the tools the catalog declares in class, in declared
// order.
func ClassMembers(class Class) []string {
	return slices.Clone(compiledClassMembers[class])
}

// IsClass reports whether the catalog declares name in class.
func IsClass(name string, class Class) bool {
	return ClassesOf(name).Has(class)
}

// ChangesFiles reports whether name's contract declares that it changes
// project files.
func ChangesFiles(name string) bool {
	contract, ok := Lookup(strings.TrimSpace(strings.ToLower(name)))
	return ok && contract.Supports(CapabilityFileChange)
}

// InvocationClasses are the class facts published for one invoked tool. OAR
// facts and workflow conditions both read them, so the two always agree.
type InvocationClasses struct {
	Task, Delegation, State bool
	Python, Program         bool
	PayloadChunkable        bool
	ChangesFiles            bool
}

// InvocationClassesOf derives the class facts of name from its contract and
// declared classes. A tool outside the catalog gets none.
func InvocationClassesOf(name string) InvocationClasses {
	classes := ClassesOf(name)
	out := InvocationClasses{
		Task:       classes.Has(ClassTaskDispatch),
		Delegation: classes.Has(ClassDelegation),
		Python:     classes.Has(ClassPythonExecution),
		Program:    classes.Has(ClassProgramExecution),
	}
	if contract, ok := Lookup(strings.TrimSpace(strings.ToLower(name))); ok {
		out.State = contract.Owner == OwnerWorkflowState
		out.PayloadChunkable = contract.ChunkablePayload
		out.ChangesFiles = contract.Supports(CapabilityFileChange)
	}
	return out
}

// CanChangeFiles reports whether a reader that holds these tools can change
// project files.
func CanChangeFiles(holds func(tool string) bool, effects CommandEffects) bool {
	return len(FileChangingTools(holds, effects)) > 0
}

// FileChangingTools are the held tools that can change project files. command
// and python do so only with the mutation effect, and a terminal only where its
// program may start.
func FileChangingTools(holds func(tool string) bool, effects CommandEffects) []string {
	var out []string
	for _, tool := range workerBranchTools() {
		if (tool == ToolCommand || tool == ToolPython) && !effects.Allows(commandEffectBit(CommandMutation)) {
			continue
		}
		if IsClass(tool, ClassTerminalProgram) && !effects.Allows(commandEffectBit(CommandExternalExec)) {
			continue
		}
		if holds(tool) {
			out = append(out, tool)
		}
	}
	return out
}

// workerBranchTools are the tools that need a private branch in a worker.
var workerBranchTools = sync.OnceValue(func() []string {
	cfg, err := nativemanifest.Load()
	if err != nil {
		return nil
	}
	return cfg.WorkerBranchTools()
})
