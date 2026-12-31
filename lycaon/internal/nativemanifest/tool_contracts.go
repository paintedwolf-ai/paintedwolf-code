package nativemanifest

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ValidateToolContracts checks the closed invocation-contract maps.
func (c Config) ValidateToolContracts() error {
	if err := c.ValidateApprovalReversibility(); err != nil {
		return err
	}
	var faults []string
	for _, tool := range c.classifiedNames() {
		owner, ok := c.Owner[tool]
		if !ok || strings.TrimSpace(owner) == "" {
			faults = append(faults, tool+" missing subsystem owner")
		}
		batch, ok := c.BatchPolicy[tool]
		if !ok {
			faults = append(faults, tool+" missing batch_policy")
		} else if !validBatchPolicy(batch) {
			faults = append(faults, fmt.Sprintf("%s batch_policy=%q", tool, batch))
		}
		lifecycle, ok := c.Lifecycle[tool]
		if !ok {
			faults = append(faults, tool+" missing lifecycle")
		} else if !validLifecycle(lifecycle) {
			faults = append(faults, fmt.Sprintf("%s lifecycle=%q", tool, lifecycle))
		}
	}
	for tool := range c.Owner {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" subsystem owner without approval_reversibility")
		}
	}
	for tool := range c.BatchPolicy {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" batch_policy without approval_reversibility")
		}
	}
	for tool, arg := range c.BatchOptInArg {
		batch, ok := c.BatchPolicy[tool]
		switch {
		case !ok:
			faults = append(faults, tool+" batch_opt_in_arg without batch_policy")
		case batch != BatchSameTool:
			faults = append(faults, tool+" batch_opt_in_arg requires same_tool batch_policy")
		}
		if strings.TrimSpace(arg) == "" {
			faults = append(faults, tool+" has empty batch_opt_in_arg")
		}
	}
	for tool, limit := range c.BatchConcurrencyLimit {
		batch, ok := c.BatchPolicy[tool]
		switch {
		case !ok:
			faults = append(faults, tool+" batch_concurrency_limit without batch_policy")
		case batch == BatchSerial:
			faults = append(faults, tool+" batch_concurrency_limit on serial tool")
		}
		if limit < 2 {
			faults = append(faults, fmt.Sprintf("%s batch_concurrency_limit=%d", tool, limit))
		}
	}
	for tool, arg := range c.BatchSerialWhenArg {
		batch, ok := c.BatchPolicy[tool]
		if !ok {
			faults = append(faults, tool+" batch_serial_when_arg without batch_policy")
		} else if batch != BatchSameTool {
			faults = append(faults, tool+" batch_serial_when_arg requires same_tool batch_policy")
		}
		arg = strings.TrimSpace(arg)
		if arg == "" {
			faults = append(faults, tool+" has empty batch_serial_when_arg")
		}
		if arg == strings.TrimSpace(c.BatchOptInArg[tool]) {
			faults = append(faults, fmt.Sprintf("%s batch_serial_when_arg equals opt-in arg %q", tool, arg))
		}
	}
	for tool, arg := range c.FileChanges.WhenArg {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" file_changes.when_arg without approval_reversibility")
		}
		if strings.TrimSpace(arg) == "" {
			faults = append(faults, tool+" has empty file_changes.when_arg")
		}
		if slices.Contains(c.ExecutionCapabilities[tool], "file_change") {
			faults = append(faults, tool+" file_changes.when_arg on a tool whose every call changes files")
		}
	}
	for _, tool := range c.FileChanges.LandsWorkerFiles {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" file_changes.lands_worker_files without approval_reversibility")
		}
		if c.FileChanges.WhenArg[tool] != "" || slices.Contains(c.ExecutionCapabilities[tool], "file_change") {
			faults = append(faults, tool+" declares its file changes twice")
		}
	}
	for tool, batch := range c.BatchPolicy {
		if batch == BatchSameTool && c.BatchConcurrencyLimit[tool] < 2 {
			faults = append(faults, tool+" same_tool batch_policy missing batch_concurrency_limit")
		}
	}
	for tool := range c.Lifecycle {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" lifecycle without approval_reversibility")
		}
	}
	for tool, order := range c.TurnOrder {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" turn_order without approval_reversibility")
		} else if !validTurnOrder(order) {
			faults = append(faults, fmt.Sprintf("%s turn_order=%q", tool, order))
		}
	}
	for tool, capabilities := range c.ExecutionCapabilities {
		if _, ok := c.Reversibility(tool); !ok {
			faults = append(faults, tool+" execution_capabilities without approval_reversibility")
		}
		seen := map[string]struct{}{}
		for _, capability := range capabilities {
			if !validExecutionCapability(capability) {
				faults = append(faults, fmt.Sprintf("%s execution_capability=%q", tool, capability))
			}
			if _, duplicate := seen[capability]; duplicate {
				faults = append(faults, fmt.Sprintf("%s duplicate execution_capability=%q", tool, capability))
			}
			seen[capability] = struct{}{}
		}
	}
	if err := c.ValidateFamilies(); err != nil {
		faults = append(faults, err.Error())
	}
	if err := c.validateAskAllowed(); err != nil {
		faults = append(faults, err.Error())
	}
	if len(faults) > 0 {
		sort.Strings(faults)
		return fmt.Errorf("invalid tool contracts: %s", strings.Join(faults, "; "))
	}
	return nil
}

func (c Config) validateAskAllowed() error {
	if err := validateToolList("ask_allowed", c.AskAllowed, func(tool string) bool {
		_, known := c.Reversibility(tool)
		return known && !c.HasOperation(tool)
	}); err != nil {
		return err
	}
	for _, tool := range c.AskAllowed {
		if c.Lifecycle[tool] == LifecycleJournaledMutation {
			return fmt.Errorf("ask_allowed: %s has a protected effect", tool)
		}
		if slices.Contains(c.ToolClasses["ask_read_only_surface"], tool) {
			continue
		}
		if slices.Contains(c.SpawnsProcess, tool) {
			return fmt.Errorf("ask_allowed: %s has a protected effect", tool)
		}
		for _, capability := range c.ExecutionCapabilities[tool] {
			if executionCapabilities[capability].protected {
				return fmt.Errorf("ask_allowed: %s has protected capability %s", tool, capability)
			}
		}
	}
	return nil
}

// ToolContractRows returns the exact sorted runtime contract table.
func (c Config) ToolContractRows() []ToolContractRow {
	chunkable := make(map[string]bool, len(c.Properties.ChunkablePayload))
	for _, tool := range c.Properties.ChunkablePayload {
		chunkable[strings.TrimSpace(tool)] = true
	}
	neutral := make(map[string]bool, len(c.SurveyNeutral))
	for _, tool := range c.SurveyNeutral {
		neutral[strings.TrimSpace(tool)] = true
	}
	detach := make(map[string]bool, len(c.DetachAfterBudget))
	for _, tool := range c.DetachAfterBudget {
		detach[strings.TrimSpace(tool)] = true
	}
	bounded := make(map[string]bool, len(c.BoundedInProcess))
	for _, tool := range c.BoundedInProcess {
		bounded[strings.TrimSpace(tool)] = true
	}
	names := c.classifiedNames()
	rows := make([]ToolContractRow, 0, len(names))
	for _, tool := range names {
		tier, _ := c.Reversibility(tool)
		rows = append(rows, ToolContractRow{
			Tool:                  tool,
			Owner:                 c.Owner[tool],
			Reversibility:         tier,
			Batch:                 c.BatchPolicy[tool],
			BatchOptInArg:         strings.TrimSpace(c.BatchOptInArg[tool]),
			BatchConcurrencyLimit: c.BatchConcurrencyLimit[tool],
			BatchSerialWhenArg:    strings.TrimSpace(c.BatchSerialWhenArg[tool]),
			TurnOrder:             c.TurnOrder[tool],
			Lifecycle:             c.Lifecycle[tool],
			AskAllowed:            slices.Contains(c.AskAllowed, tool),
			Capabilities:          append([]string(nil), c.ExecutionCapabilities[tool]...),
			LandsWorkerFiles:      slices.Contains(c.FileChanges.LandsWorkerFiles, tool),
			FileChangeWhenArg:     strings.TrimSpace(c.FileChanges.WhenArg[tool]),

			ChunkablePayload:  chunkable[tool],
			SurveyNeutral:     neutral[tool],
			DetachAfterBudget: detach[tool],
			SessionScope:      strings.TrimSpace(c.SessionScope[tool]),
			SocketArg:         strings.TrimSpace(c.SocketArg[tool]),
			BoundedInProcess:  bounded[tool],

			SecretReferenceSurface: strings.TrimSpace(c.SecretReferenceSurface[tool]),
			SecretReferenceArgs:    append([]string(nil), c.SecretReferenceArgs[tool]...),
			PaginatedArguments:     append([]string(nil), c.Properties.PaginatedArguments[tool]...),
			KeystrokeArg:           strings.TrimSpace(c.Properties.KeystrokeArg[tool]),
			DisplayOnlyArgs:        append([]string(nil), c.Properties.DisplayOnlyArgs[tool]...),
			ProgramResultVersion:   c.Properties.ProgramResultVersion[tool],
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Tool < rows[j].Tool })
	return rows
}

// ToolContractRow is one generated tool-invocation contract.
type ToolContractRow struct {
	Tool          string
	Owner         string
	Reversibility string
	Batch         string
	BatchOptInArg string
	// BatchConcurrencyLimit caps a concurrent run below the host ceiling.
	BatchConcurrencyLimit int
	// BatchSerialWhenArg disables sibling execution when this argument is present.
	BatchSerialWhenArg string
	TurnOrder          string
	Lifecycle          string
	AskAllowed         bool
	Capabilities       []string
	// LandsWorkerFiles marks tools that land changes reviewed where a worker made them.
	LandsWorkerFiles bool
	// FileChangeWhenArg names the argument whose presence makes a call change files.
	FileChangeWhenArg string
	// ChunkablePayload marks a tool whose arguments can be split across calls.
	ChunkablePayload bool
	// SurveyNeutral marks a bookkeeping tool that neither observes nor acts.
	SurveyNeutral bool
	// DetachAfterBudget marks a read-only tool whose call may outlive its foreground wait.
	DetachAfterBudget bool
	// SessionScope is the session shape this tool belongs to, empty for either.
	SessionScope string
	// SocketArg names the argument whose AF_UNIX socket the tool dials itself.
	SocketArg string
	// BoundedInProcess marks a tool that executes synchronously in-process.
	BoundedInProcess bool
	// SecretReferenceSurface names the outbound screen for resolved managed-secret references.
	SecretReferenceSurface string
	// SecretReferenceArgs names the value slots resolved when SecretReferenceSurface is SecretSurfaceFile.
	SecretReferenceArgs []string
	// PaginatedArguments names pagination arguments checked on unpaginated survey overflow.
	PaginatedArguments []string
	// KeystrokeArg names the argument carrying terminal keystrokes for decoding and masking.
	KeystrokeArg string
	// DisplayOnlyArgs names arguments omitted from invocation argument digests.
	DisplayOnlyArgs []string
	// ProgramResultVersion names a non-default command-program result version emitted by a tool.
	ProgramResultVersion int
}

// ValidateToolClasses checks each tool_classes list: a snake_case class name
// and unique, known members.
func (c Config) ValidateToolClasses(known func(string) bool) error {
	for _, class := range c.ToolClassNames() {
		if !snakeCaseName(class) {
			return fmt.Errorf("tool_classes: class name %q is not snake_case", class)
		}
		if len(c.ToolClasses[class]) == 0 {
			return fmt.Errorf("tool_classes: class %s lists no tools", class)
		}
		if err := validateToolList("tool_classes."+class, c.ToolClasses[class], known); err != nil {
			return err
		}
	}
	return c.validateExecutionReceipts()
}

// ValidateRetiredToolClasses requires each retired_tool_classes entry to name
// a retired tool with no live row, and declared classes.
func (c Config) ValidateRetiredToolClasses(retired, known func(string) bool) error {
	for tool, classes := range c.RetiredToolClasses {
		if !retired(tool) || known(tool) {
			return fmt.Errorf("retired_tool_classes: %s is not a retired tool without a live row", tool)
		}
		for _, class := range classes {
			if _, ok := c.ToolClasses[class]; !ok {
				return fmt.Errorf("retired_tool_classes.%s: unknown class %q", tool, class)
			}
		}
	}
	return nil
}

// validateExecutionReceipts requires every execution_receipt tool to start a
// host process or poll work one started: a receipt row reports a program run.
// A spawning tool need not produce one; renderers and page tools spawn
// helpers without running the caller's program.
func (c Config) validateExecutionReceipts() error {
	for _, tool := range c.ToolClasses["execution_receipt"] {
		if !slices.Contains(c.SpawnsProcess, tool) && !slices.Contains(c.ToolClasses["polls_work"], tool) {
			return fmt.Errorf("tool_classes.execution_receipt: %s neither spawns a process nor polls work", tool)
		}
	}
	return nil
}

// ToolClassNames returns the declared tool classes, sorted.
func (c Config) ToolClassNames() []string {
	out := make([]string, 0, len(c.ToolClasses))
	for class := range c.ToolClasses {
		out = append(out, class)
	}
	sort.Strings(out)
	return out
}

// ToolClassesOf returns the sorted classes that list tool.
func (c Config) ToolClassesOf(tool string) []string {
	var out []string
	for _, class := range c.ToolClassNames() {
		if slices.ContainsFunc(c.ToolClasses[class], func(member string) bool { return strings.TrimSpace(member) == tool }) {
			out = append(out, class)
		}
	}
	return out
}

func snakeCaseName(name string) bool {
	if name == "" || name[0] == '_' || name[len(name)-1] == '_' {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && r != '_' {
			return false
		}
	}
	return true
}
