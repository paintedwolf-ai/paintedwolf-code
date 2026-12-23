package toolcontract

import (
	"fmt"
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
	return slices.DeleteFunc(slices.Clone(RetiredNames()), func(name string) bool { return !RetiredEditor(name) })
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
