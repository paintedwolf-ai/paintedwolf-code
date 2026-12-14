package invocation

import (
	"fmt"
	"path"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// activityGroupDef is a display group and its headline tier within a phase:
// 0 for setup and bookkeeping, 1 for the main work, 2 for codebase-wide passes.
type activityGroupDef struct {
	name         string
	headlineTier int
}

var (
	groupProcessingOutput      = activityGroupDef{name: "Processing output", headlineTier: 0}
	groupInspectingEnvironment = activityGroupDef{name: "Inspecting environment", headlineTier: 0}
	groupInspectingProcesses   = activityGroupDef{name: "Inspecting processes", headlineTier: 0}
	groupCheckingFileMetadata  = activityGroupDef{name: "Checking file metadata", headlineTier: 0}
	groupSearchingCodebase     = activityGroupDef{name: "Searching codebase", headlineTier: 1}
	groupReadingFiles          = activityGroupDef{name: "Reading files", headlineTier: 1}
	groupComparingFiles        = activityGroupDef{name: "Comparing files", headlineTier: 1}
	groupInspectingGit         = activityGroupDef{name: "Inspecting Git", headlineTier: 1}
	groupMappingCodebase       = activityGroupDef{name: "Mapping codebase", headlineTier: 2}
	groupSummarizingSource     = activityGroupDef{name: "Summarizing source", headlineTier: 2}
	groupRunningCommands       = activityGroupDef{name: "Running commands", headlineTier: 0}
	groupControllingProcesses  = activityGroupDef{name: "Controlling processes", headlineTier: 0}
	groupAccessingTheNetwork   = activityGroupDef{name: "Accessing the network", headlineTier: 0}
	groupSyncingGitRemote      = activityGroupDef{name: "Syncing Git remote", headlineTier: 0}
	groupRunningPrograms       = activityGroupDef{name: "Running programs", headlineTier: 1}
	groupManagingFiles         = activityGroupDef{name: "Managing files", headlineTier: 0}
	groupArchivingFiles        = activityGroupDef{name: "Archiving files", headlineTier: 0}
	groupManagingGitBranches   = activityGroupDef{name: "Managing Git branches", headlineTier: 0}
	groupEditingFiles          = activityGroupDef{name: "Editing files", headlineTier: 1}
	groupRecordingGitChanges   = activityGroupDef{name: "Recording Git changes", headlineTier: 1}
)

// Phase is the typed fold and headline key; group names the display group.
// process marks an external process launch so folding, subjects, and row
// targets never compare display labels.
type activityRule struct {
	role, label string
	group       activityGroupDef
	phase       api.CommandActivityPhase
	process     bool
}

func makeActivityRule(role string, group activityGroupDef, label string, phase api.CommandActivityPhase) activityRule {
	return activityRule{role: role, group: group, label: label, phase: phase}
}

// Classification precedence: containers and launches, codebase mapping and
// summarization, version control, file mutations, network and process control,
// read-only file work, then environment inspection and pipeline output.
func activityPresentation(input activityInput) activityRule {
	receipt := input.receipt
	cmd := receipt.NativeCommand
	if cmd == "" {
		cmd = input.operation
	}
	isReadOnly := receipt.Lifecycle == "read_only" || hasActivityClass(receipt, "read_only")
	isMutation := hasActivityClass(receipt, "mutation")
	if input.operation == "program &" {
		return makeActivityRule("primary", groupRunningPrograms, "Start background job", "execute")
	}
	if strings.HasPrefix(input.operation, "program ") {
		return makeActivityRule("container", groupRunningCommands, "Run command", "execute")
	}
	if receipt.EffectMode == "external" || cmd == "external" || (input.operation == "command" && receipt.Owner == "processes") {
		return activityRule{role: "primary", group: groupRunningPrograms, label: "Run process", phase: "execute", process: true}
	}
	if input.operation == "cd" || cmd == "cd" {
		return makeActivityRule("context", groupInspectingEnvironment, "Change directory", "inspect")
	}
	if input.operation == "survey_repo" || cmd == "repo-map" || cmd == "survey-repo" {
		return makeActivityRule("primary", groupMappingCodebase, "Map repository", "inspect")
	}
	if cmd == "outline" {
		return makeActivityRule("primary", groupMappingCodebase, "Outline symbols", "inspect")
	}
	if input.operation == "summarize" || cmd == "summarize" {
		return makeActivityRule("primary", groupSummarizingSource, "Summarize source", "inspect")
	}
	if strings.HasPrefix(input.operation, "git") || input.family == "git" {
		switch {
		case cmd == "git grep":
			return makeActivityRule("primary", groupSearchingCodebase, "Search text", "inspect")
		case cmd == "git fetch" || cmd == "git pull" || cmd == "git push" || cmd == "git clone" || cmd == "git ls-remote":
			return makeActivityRule("primary", groupSyncingGitRemote, "Sync Git remote", "execute")
		case input.operation == "git_commit" || cmd == "git commit":
			return makeActivityRule("primary", groupRecordingGitChanges, "Create commit", "mutate")
		case (input.operation == "git_add" || cmd == "git add" || cmd == "git rm" || cmd == "git mv") && !isReadOnly:
			return makeActivityRule("primary", groupRecordingGitChanges, "Stage changes", "mutate")
		case (input.operation == "git_checkout" || cmd == "git checkout" || cmd == "git switch" || cmd == "git worktree") && !isReadOnly:
			return makeActivityRule("primary", groupManagingGitBranches, "Switch branch", "mutate")
		case (input.operation == "git_merge" || cmd == "git merge" || cmd == "git rebase" || cmd == "git cherry-pick" || cmd == "git apply") && !isReadOnly:
			return makeActivityRule("primary", groupManagingGitBranches, "Merge or rebase", "mutate")
		case (input.operation == "git_restore" || input.operation == "git_stash" || cmd == "git restore" || cmd == "git stash" || cmd == "git reset" || cmd == "git revert" || cmd == "git clean") && !isReadOnly:
			return makeActivityRule("primary", groupManagingGitBranches, "Stash or restore", "mutate")
		case !isReadOnly:
			return makeActivityRule("primary", groupRecordingGitChanges, "Change Git state", "mutate")
		case input.operation == "git_status" || cmd == "git status":
			return makeActivityRule("primary", groupInspectingGit, "Check Git status", "inspect")
		case input.operation == "git_diff" || input.operation == "git_show" || cmd == "git diff" || cmd == "git show" || cmd == "git cat-file" || cmd == "git apply":
			return makeActivityRule("primary", groupInspectingGit, "Compare Git changes", "inspect")
		case input.operation == "git_log" || input.operation == "git_blame" || cmd == "git log" || cmd == "git blame" || cmd == "git reflog" || cmd == "git shortlog" || strings.HasPrefix(cmd, "git bisect"):
			return makeActivityRule("primary", groupInspectingGit, "Read Git history", "inspect")
		default:
			return makeActivityRule("primary", groupInspectingGit, "List Git refs", "inspect")
		}
	}
	if isMutation {
		switch {
		case input.operation == "code_rewrite" || cmd == "code-rewrite":
			return makeActivityRule("primary", groupEditingFiles, "Rewrite code", "mutate")
		case input.operation == "jq_edit" || cmd == "jq-edit":
			return makeActivityRule("primary", groupEditingFiles, "Update data file", "mutate")
		case input.operation == "edit" || input.operation == "replace_lines" || cmd == "edit" || cmd == "replace-lines" || cmd == "patch" || cmd == "sed":
			return makeActivityRule("primary", groupEditingFiles, "Edit file", "mutate")
		case input.operation == "write" || cmd == "write" || cmd == "tee" || cmd == "touch":
			return makeActivityRule("primary", groupEditingFiles, "Write file", "mutate")
		case input.family == "archive" || input.operation == "extract_archive" || cmd == "tar" || cmd == "unzip" || cmd == "zip" || cmd == "gzip" || cmd == "gunzip":
			return makeActivityRule("primary", groupArchivingFiles, "Extract or archive", "mutate")
		case input.operation == "mkdir" || cmd == "mkdir" || cmd == "mktemp":
			return makeActivityRule("primary", groupManagingFiles, "Create directory", "mutate")
		case input.operation == "move" || input.operation == "copy" || cmd == "mv" || cmd == "cp" || cmd == "ln":
			return makeActivityRule("primary", groupManagingFiles, "Move or copy files", "mutate")
		case input.operation == "delete" || cmd == "rm" || cmd == "rmdir":
			return makeActivityRule("primary", groupManagingFiles, "Remove files", "mutate")
		case input.operation == "chmod" || input.operation == "chown" || cmd == "chmod" || cmd == "chown":
			return makeActivityRule("primary", groupManagingFiles, "Change permissions", "mutate")
		case len(activityPaths(input.arguments, "write")) == 0:
			// A producer whose only mutation is its redirect supports the write that names the file.
			return makeActivityRule("support", groupEditingFiles, "Write file", "mutate")
		default:
			return makeActivityRule("primary", groupEditingFiles, "Write file", "mutate")
		}
	}
	if hasActivityClass(receipt, "network_egress") || input.operation == "http_request" || cmd == "curl" {
		return makeActivityRule("primary", groupAccessingTheNetwork, "Fetch URL", "execute")
	}
	if input.operation == "process_signal" || cmd == "kill" || cmd == "pkill" {
		return makeActivityRule("primary", groupControllingProcesses, "Stop process", "execute")
	}
	if cmd == "wait" || cmd == "sleep" || cmd == "timeout" {
		return makeActivityRule("primary", groupControllingProcesses, "Wait for process", "execute")
	}
	reads := activityPaths(input.arguments, "read")
	switch {
	case input.operation == "find" || input.operation == "list_dir" || cmd == "find" || cmd == "ls" || cmd == "tree":
		return makeActivityRule("primary", groupSearchingCodebase, "Find files", "inspect")
	case input.operation == "grep" || cmd == "grep" || cmd == "rg" || (input.family == "search" && len(reads) > 0):
		return makeActivityRule("primary", groupSearchingCodebase, "Search text", "inspect")
	case (input.operation == "jq" || cmd == "jq" || cmd == "yq" || input.family == "query") && len(reads) > 0 && !input.pipeline:
		return makeActivityRule("primary", groupSearchingCodebase, "Query data", "inspect")
	case input.operation == "diff" || cmd == "diff" || cmd == "cmp" || (cmd == "comm" && len(reads) > 0):
		return makeActivityRule("primary", groupComparingFiles, "Compare files", "inspect")
	case (input.family == "archive" || cmd == "tar" || cmd == "unzip" || cmd == "zip") && cmd != "zcat":
		return makeActivityRule("primary", groupCheckingFileMetadata, "List archive", "inspect")
	case input.operation == "stat" || cmd == "stat" || cmd == "du" || cmd == "df" || cmd == "readlink" || cmd == "realpath" || cmd == "md5sum" || cmd == "sha1sum" || cmd == "sha256sum" || cmd == "sha512sum" || cmd == "shasum" || ((input.operation == "wc" || cmd == "wc") && len(reads) > 0 && !input.pipeline):
		return makeActivityRule("primary", groupCheckingFileMetadata, "Check file info", "inspect")
	case (cmd == "hexdump" || cmd == "od" || cmd == "xxd" || cmd == "base64" || cmd == "file") && len(reads) > 0 && !input.pipeline:
		return makeActivityRule("primary", groupReadingFiles, "Inspect binary", "inspect")
	case (input.family == "inspect" || input.family == "sed" || isReadOnly) && len(reads) > 0:
		return makeActivityRule("primary", groupReadingFiles, "Read file", "inspect")
	}
	if input.operation == "process_list" || cmd == "ps" || cmd == "pgrep" || cmd == "lsof" || cmd == "jobs" {
		return makeActivityRule("primary", groupInspectingProcesses, "Check processes", "inspect")
	}
	if !input.pipeline && (cmd == "pwd" || cmd == "env" || cmd == "printenv" || cmd == "uname" || cmd == "hostname" || cmd == "whoami" || cmd == "id" || cmd == "nproc" || cmd == "ulimit" || cmd == "which" || cmd == "type" || cmd == "date") {
		return makeActivityRule("primary", groupInspectingEnvironment, "Check environment", "inspect")
	}
	if isReadOnly {
		if input.pipeline || len(reads) == 0 {
			return makeActivityRule("support", groupProcessingOutput, "Filter output", "inspect")
		}
		return makeActivityRule("primary", groupProcessingOutput, "Filter output", "inspect")
	}
	return makeActivityRule("primary", groupRunningCommands, "Run command", "execute")
}

// Steps read as actions: label with subject when the operation has one.
func activityStepLabel(g activityGroup) string {
	rule := activityPresentation(g.input)
	if subject := activitySubject(g.input); subject != "" {
		return boundedActivityText(rule.label + " · " + subject)
	}
	if command := g.input.receipt.Command; command != "" {
		return boundedActivityText(command)
	}
	return rule.label
}

func hasActivityClass(receipt api.CommandExecutionReceipt, class string) bool {
	for _, value := range receipt.EffectClasses {
		if value == class {
			return true
		}
	}
	return false
}

func stringArgument(arguments map[string]any, name string) string {
	value, _ := arguments[name].(string)
	return value
}

func activityPaths(arguments map[string]any, role string) []string {
	targets, _ := arguments["path_targets"].(map[string]any)
	paths, _ := targets[role].([]any)
	result := make([]string, 0, len(paths))
	for _, path := range paths {
		if value, ok := path.(string); ok {
			result = append(result, value)
		}
	}
	if len(result) == 0 && role == "read" {
		if path := stringArgument(arguments, "path"); path != "" {
			result = append(result, path)
		}
	}
	return result
}

func activitySubject(input activityInput) string {
	if input.operation == "program &" {
		return ""
	}
	if input.operation == "summarize" || input.receipt.NativeCommand == "summarize" {
		if subject, ok := summarizeActivitySubject(input); ok {
			return subject
		}
	}
	if input.operation == "survey_repo" || input.receipt.NativeCommand == "repo-map" || input.receipt.NativeCommand == "survey-repo" {
		if subject, ok := surveyActivitySubject(input); ok {
			return subject
		}
	}
	if query := stringArgument(input.arguments, "query"); query != "" {
		return boundedActivityText(query)
	}
	if pattern := stringArgument(input.arguments, "pattern"); pattern != "" {
		return boundedActivityText(pattern)
	}
	if url := stringArgument(input.arguments, "url"); url != "" {
		return boundedActivityText(url)
	}
	if message := stringArgument(input.arguments, "message"); message != "" {
		return boundedActivityText(message)
	}
	if activityPresentation(input).process {
		if command := stringArgument(input.arguments, "command"); command != "" {
			return boundedActivityText(command)
		}
	}
	for _, role := range []string{"write", "read"} {
		if paths := activityPaths(input.arguments, role); len(paths) > 0 {
			return boundedActivityText(pathSummary(paths))
		}
	}
	return boundedActivityText(input.receipt.Command)
}

// pathSummary names one path, or the first of many.
func pathSummary(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	if len(paths) == 1 {
		return paths[0]
	}
	return fmt.Sprintf("%s · multiple paths", paths[0])
}

// Summarize subjects lead with the summarized path and the requested focus.
func summarizeActivitySubject(input activityInput) (string, bool) {
	focus := stringArgument(input.arguments, "focus")
	if focus == "" {
		focus = stringArgument(input.arguments, "task")
	}
	reads := activityPaths(input.arguments, "read")
	switch {
	case len(reads) > 0 && focus != "":
		return boundedActivityText(fmt.Sprintf("%s — %s", pathSummary(reads), focus)), true
	case len(reads) > 0:
		return boundedActivityText(pathSummary(reads)), true
	case focus != "":
		return boundedActivityText(focus), true
	}
	return "", false
}

// Survey subjects lead with the mapped path and the requested bundle.
func surveyActivitySubject(input activityInput) (string, bool) {
	bundle := stringArgument(input.arguments, "bundle")
	reads := activityPaths(input.arguments, "read")
	switch {
	case len(reads) > 0 && bundle != "":
		return boundedActivityText(fmt.Sprintf("%s · %s", pathSummary(reads), bundle)), true
	case len(reads) > 0:
		return boundedActivityText(pathSummary(reads)), true
	case bundle != "":
		return boundedActivityText(bundle), true
	}
	return "", false
}

func boundedActivityText(value string) string {
	const maximum = 256
	runes := []rune(value)
	if len(runes) > maximum {
		return string(runes[:maximum]) + "…"
	}
	return value
}

// activityProcessTarget returns the screened one-line command for an external
// process or background launch, shortening a leading unquoted executable path
// to its last element without parsing the command text.
func activityProcessTarget(input activityInput) string {
	command := stringArgument(input.arguments, "command")
	if command == "" {
		command = input.receipt.Command
	}
	command = oneLineActivityText(command)
	if command == "" {
		return ""
	}
	if executable := stringArgument(input.arguments, "executable"); executable != "" {
		if shortened, ok := shortenExecutablePrefix(command, executable); ok {
			command = shortened
		}
	}
	return boundedActivityText(command)
}

// oneLineActivityText puts command text on one line by replacing line breaks
// and tabs with a single space while preserving ordinary interior spaces.
func oneLineActivityText(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(value))
	inBreak := false
	for _, r := range value {
		if r == '\r' || r == '\n' || r == '\t' {
			if !inBreak {
				b.WriteByte(' ')
				inBreak = true
			}
			continue
		}
		inBreak = false
		b.WriteRune(r)
	}
	return b.String()
}

func shortenExecutablePrefix(command, executable string) (string, bool) {
	if !strings.ContainsAny(executable, "/\\") {
		return "", false
	}
	rest, ok := strings.CutPrefix(command, executable)
	if !ok || (rest != "" && rest[0] != ' ') {
		return "", false
	}
	base := path.Base(strings.ReplaceAll(executable, "\\", "/"))
	if base == "" || base == "." || base == ".." || base == "/" {
		return "", false
	}
	return base + rest, true
}
