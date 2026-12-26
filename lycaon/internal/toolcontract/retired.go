package toolcontract

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/nativemanifest"
)

// MarkdownNoteContract is the content contract for user-facing text a model
// publishes in place of a call.
const MarkdownNoteContract = "paintedwolf.markdown_note"

// Retirement is the successor schemas/agent-public-retirements.json records for
// a retired tool: tool names, or a content contract when no call replaces it.
type Retirement struct {
	Successors       []string
	ContentContract  string
	PriorDisposition string
	// PriorEffect is what the tool did to files in the releases that had it.
	PriorEffect string
}

// RetiredNames returns the retired tool names with no live tool or command
// operation, sorted.
func RetiredNames() []string {
	return slices.Clone(retiredNames())
}

var retiredNames = sync.OnceValue(func() []string {
	var out []string
	for name := range compiledRetirements {
		if retiredWithoutRow(name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
})

// RetiredEditor reports a retired tool that changed the content of existing
// files.
func RetiredEditor(name string) bool {
	retirement, ok := Retired(name)
	return ok && retirement.PriorEffect == nativemanifest.RetiredEditsFiles
}

// RetiredEditors lists the retired tools that changed the content of existing
// files, sorted.
func RetiredEditors() []string {
	return FormerTools("", true)
}

// FormerTools returns the sorted retired tool names whose work an action
// running command performs: retired tools linked to command in the catalog (or
// command itself if retired), non-command retired tools sharing a tool class
// with command, and retired editing tools when editsExisting is true.
func FormerTools(command string, editsExisting bool) []string {
	found := map[string]bool{}
	collectFormerTools(found, command, editsExisting)
	if len(found) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(found))
}

// FormerToolsForStage returns the sorted retired tool names whose work a bound
// execution stage performs, resolving its decoded argv command form and
// operation identity.
func FormerToolsForStage(stage ExecutionStage, editsExisting bool) []string {
	found := map[string]bool{}
	if cmd := stageCommandFromArgv(stage.Argv); cmd != "" {
		collectFormerTools(found, cmd, editsExisting)
	}
	if op := strings.TrimSpace(stage.OperationID); op != "" {
		collectFormerTools(found, op, editsExisting)
	}
	if editsExisting && len(found) == 0 {
		collectFormerTools(found, "", true)
	}
	if len(found) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(found))
}

func collectFormerTools(found map[string]bool, command string, editsExisting bool) {
	if cmd := strings.TrimSpace(command); cmd != "" {
		if ids, err := CommandPolicyIdentities(cmd); err == nil {
			for candidate := range ids.All {
				if _, retired := Retired(candidate); retired {
					found[candidate] = true
				}
			}
		} else if _, retired := Retired(cmd); retired {
			found[cmd] = true
		}
		if classes := ClassesOf(cmd); classes != 0 {
			for _, name := range retiredNames() {
				if !RetiredEditor(name) && classes&ClassesOf(name) != 0 {
					found[name] = true
				}
			}
		}
	}
	if editsExisting {
		for name := range compiledRetirements {
			if RetiredEditor(name) {
				found[name] = true
			}
		}
	}
}

func stageCommandFromArgv(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	head := strings.TrimSpace(argv[0])
	if head == "" {
		return ""
	}
	head = filepath.Base(head)
	index, err := policyIdentitiesByCommand()
	if err != nil {
		return head
	}
	maxTokens := min(3, len(argv))
	for n := maxTokens; n >= 1; n-- {
		parts := make([]string, n)
		parts[0] = head
		for i := 1; i < n; i++ {
			parts[i] = strings.TrimSpace(argv[i])
		}
		candidate := strings.Join(parts, " ")
		if len(index[candidate]) > 0 {
			return candidate
		}
	}
	return head
}

func retiredWithoutRow(name string) bool {
	_, live := Lookup(name)
	return !live && !IsCommandOperation(name)
}

// Retired reports the recorded successor of a retired tool name.
func Retired(name string) (Retirement, bool) {
	retirement, ok := compiledRetirements[strings.TrimSpace(name)]
	return retirement, ok
}

// RetiredToolError is an authored reference to a retired tool. Site names where
// the reference was authored; Retirement carries the recorded successor.
type RetiredToolError struct {
	Site       string
	Tool       string
	Retirement Retirement
}

func (e *RetiredToolError) Error() string {
	text := fmt.Sprintf("%s names retired tool %q", e.Site, e.Tool)
	if len(e.Retirement.Successors) > 0 {
		text += "; use " + strings.Join(e.Retirement.Successors, " or ")
	}
	return text
}

// RetiredUse refuses an authored name that the host retired. A name still live
// as a tool or command operation is not a retired use.
func RetiredUse(site, name string) error {
	name = strings.TrimSpace(name)
	if !retiredWithoutRow(name) {
		return nil
	}
	retirement, ok := Retired(name)
	if !ok {
		return nil
	}
	return &RetiredToolError{Site: site, Tool: name, Retirement: retirement}
}

// RetiredToPublishedText reports a retired tool whose job is now text the
// model publishes, as opposed to host-owned content it receives.
func RetiredToPublishedText(name string) bool {
	contract, ok := compiledRetiredToContent[name]
	return ok && contract == MarkdownNoteContract
}

// RetiredToCommand reports a retired tool whose recorded public successor
// includes command, independent of live native program dispositions.
func RetiredToCommand(name string) bool {
	retirement, ok := Retired(name)
	return ok && slices.Contains(retirement.Successors, "command")
}
