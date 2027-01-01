// Command codegen-native-tool-contracts emits native tool contracts.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/format"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fatal(err)
	}
}

func run(args []string, stdout io.Writer) error {
	return runWithManifest(args, stdout, nativemanifest.Load)
}

type generatedOutput struct {
	path string
	body []byte
	hint string
}

func writeOrCheckOutputs(outputs []generatedOutput, check bool, stdout io.Writer) error {
	if check {
		for _, out := range outputs {
			existing, err := os.ReadFile(out.path) // #nosec G304 -- path from Taskfile
			if err != nil || string(existing) != string(out.body) {
				return fmt.Errorf("stale %s (%s) — run ./task codegen:native-tool-contracts", out.path, out.hint)
			}
		}
		_, err := fmt.Fprintln(stdout, "native tool contract codegen OK")
		return err
	}
	for _, out := range outputs {
		if err := os.MkdirAll(filepath.Dir(out.path), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(out.path, out.body, 0o600); err != nil { // #nosec G306 -- generated artifact
			return err
		}
		if _, err := fmt.Fprintln(stdout, "wrote", out.path); err != nil {
			return err
		}
	}
	return nil
}

func runWithManifest(args []string, stdout io.Writer, load func() (nativemanifest.Config, error)) error {
	flags := flag.NewFlagSet("codegen-native-tool-contracts", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	outGo := flags.String("out-go", "", "output path for approval_tiers.generated.go")
	outContractGo := flags.String("out-contract-go", "", "output path for contracts.generated.go")
	outConditionKindsGo := flags.String("out-condition-kinds-go", "", "output path for watchkind kinds.generated.go")
	outConditionKindsAPIGo := flags.String("out-condition-kinds-api-go", "", "output path for pkg/api watch condition kinds")
	outConditionKindsOpenAPI := flags.String("out-condition-kinds-openapi", "", "output path for the OpenAPI watch condition kind fragment")
	outHTTPArgumentsGo := flags.String("out-http-arguments-go", "", "output path for http_arguments.generated.go")
	outCheckLimitsGo := flags.String("out-check-limits-go", "", "output path for progress check_limits.generated.go")
	retirementsPath := flags.String("retirements", "", "path to schemas/agent-public-retirements.json")
	check := flags.Bool("check", false, "exit 1 if any output is stale")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *outGo == "" || *outContractGo == "" || *outHTTPArgumentsGo == "" || *outCheckLimitsGo == "" || *retirementsPath == "" ||
		*outConditionKindsGo == "" || *outConditionKindsAPIGo == "" || *outConditionKindsOpenAPI == "" {
		return fmt.Errorf("--out-go, --out-contract-go, --out-condition-kinds-go, --out-condition-kinds-api-go, --out-condition-kinds-openapi, --out-http-arguments-go, --out-check-limits-go and --retirements are required")
	}
	retirements, err := loadToolRetirements(*retirementsPath)
	if err != nil {
		return err
	}

	cfg, err := load()
	if err != nil {
		return err
	}
	if err := validateNativeManifest(cfg, retirements); err != nil {
		return err
	}

	reversible, recoverable, irreversible := cfg.ToolsByTier()
	reversibleOps, recoverableOps, irreversibleOps := cfg.OperationsByTier()
	goBody, err := gofmtSource(renderGo(
		reversible, recoverable, irreversible,
		reversibleOps, recoverableOps, irreversibleOps,
		cfg.CommandScopedTools(), cfg.PathScopedTools(),
		cfg.ProcessSpawningTools(), cfg.PathMutatingTools(),
	))
	if err != nil {
		return err
	}
	contractBody, err := renderToolContracts(cfg, retirements)
	if err != nil {
		return err
	}
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return err
	}
	inspection, err := renderScanInspectionTools(cfg, schemas)
	if err != nil {
		return err
	}
	contractBody, err = gofmtSource(append(contractBody, inspection...))
	if err != nil {
		return err
	}
	httpTool, httpArguments, err := httpArgumentTable(cfg.ToolContractRows(), schemas)
	if err != nil {
		return err
	}
	httpArgumentsBody, err := gofmtSource(renderHTTPArguments(httpTool, httpArguments))
	if err != nil {
		return err
	}
	limits, err := checkLimits(schemas)
	if err != nil {
		return err
	}
	checkLimitsBody, err := gofmtSource(renderCheckLimits(limits))
	if err != nil {
		return err
	}
	conditionKinds, err := loadConditionKindTable()
	if err != nil {
		return err
	}
	conditionKindsBody, err := gofmtSource(renderConditionKindsGo(conditionKinds))
	if err != nil {
		return err
	}
	conditionKindsAPIBody, err := gofmtSource(renderConditionKindsAPIGo(conditionKinds))
	if err != nil {
		return err
	}

	outputs := []generatedOutput{
		{*outGo, goBody, "Go approval tiers"},
		{*outContractGo, contractBody, "Go tool contracts"},
		{*outConditionKindsGo, conditionKindsBody, "Go condition kinds"},
		{*outConditionKindsAPIGo, conditionKindsAPIBody, "pkg/api condition kinds"},
		{*outConditionKindsOpenAPI, renderConditionKindsOpenAPI(conditionKinds), "OpenAPI condition kinds"},
		{*outHTTPArgumentsGo, httpArgumentsBody, "Go HTTP argument egress"},
		{*outCheckLimitsGo, checkLimitsBody, "Go check limits"},
	}
	return writeOrCheckOutputs(outputs, *check, stdout)
}

// validateNativeManifest checks every declared native tool contract table.
func validateNativeManifest(cfg nativemanifest.Config, retirements map[string]toolRetirement) error {
	if err := cfg.ValidateToolContracts(); err != nil {
		return err
	}
	known := cfg.KnownTool
	for _, check := range []func(func(string) bool) error{
		cfg.ValidateGrantTargetScopes,
		cfg.ValidateSpawnsProcess,
		cfg.ValidateSurveyNeutral,
		cfg.ValidateToolClasses,
		cfg.ValidateBoundedInProcess,
		cfg.ValidateChunkablePayload,
		cfg.ValidateSessionScope,
		cfg.ValidateSocketArg,
		cfg.ValidateCommandActivity,
		cfg.ValidateSecretReferenceSurface,
		cfg.ValidateSecretReferenceArgs,
		cfg.ValidateGrantIdentityNeutralArgs,
		cfg.ValidatePaginatedArguments,
		cfg.ValidateKeystrokeArg,
		cfg.ValidateDisplayOnlyArgs,
		cfg.ValidateMultiRoot,
	} {
		if err := check(known); err != nil {
			return err
		}
	}
	retired := func(tool string) bool {
		_, ok := retirements[tool]
		return ok
	}
	if err := cfg.ValidateRetiredToolClasses(retired, known); err != nil {
		return err
	}
	// Path mutations include host-produced tools without model schemas.
	knownOrHostProduced := func(tool string) bool {
		return known(tool) || cfg.HasHostProducedTool(tool)
	}
	if err := cfg.ValidateMutatesPath(knownOrHostProduced); err != nil {
		return err
	}
	return cfg.ValidateMutatesContent(knownOrHostProduced)
}

// gofmtSource canonicalizes generated Go before drift checks.
func gofmtSource(body []byte) ([]byte, error) {
	formatted, err := format.Source(body)
	if err != nil {
		return nil, fmt.Errorf("format generated Go: %w", err)
	}
	return formatted, nil
}

func renderGo(reversible, recoverable, irreversible, reversibleOps, recoverableOps, irreversibleOps, commandScoped, pathScoped, processSpawning, pathMutating []string) []byte {
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-native-tool-contracts. DO NOT EDIT.\n\n")
	b.WriteString("package settings\n\n")
	b.WriteString("// Approval tiers come from platform/tools/native-tools.yaml.\n")
	b.WriteString("var (\n")
	writeGoSlice(&b, "reversibleTools", reversible)
	writeGoSlice(&b, "recoverableTools", recoverable)
	writeGoSlice(&b, "irreversibleTools", irreversible)
	b.WriteString("\n")
	b.WriteString("\t// Native operations reached through command.\n")
	writeGoSlice(&b, "reversibleOperations", reversibleOps)
	writeGoSlice(&b, "recoverableOperations", recoverableOps)
	writeGoSlice(&b, "irreversibleOperations", irreversibleOps)
	b.WriteString("\n")
	b.WriteString("\t// Command grants match exact structured arguments.\n")
	writeGoSlice(&b, "commandScopedTools", commandScoped)
	b.WriteString("\n")
	b.WriteString("\t// Path grants match path predicates.\n")
	writeGoSlice(&b, "pathScopedTools", pathScoped)
	b.WriteString("\n")
	b.WriteString("\t// processSpawningTools derive unobserved-channel facts from declared tool identity.\n")
	writeGoSlice(&b, "processSpawningTools", processSpawning)
	b.WriteString("\n")
	b.WriteString("\t// Declared write targets undergo protected-sink checks.\n")
	writeGoSlice(&b, "pathMutatingTools", pathMutating)
	b.WriteString(")\n")
	return b.Bytes()
}

func renderContractRow(b *bytes.Buffer, row nativemanifest.ToolContractRow) error {
	caps, err := capabilitiesConstant(row.Capabilities)
	if err != nil {
		return fmt.Errorf("%s: %w", row.Tool, err)
	}
	rev, err := reversibilityConstant(row.Reversibility)
	if err != nil {
		return fmt.Errorf("%s: %w", row.Tool, err)
	}
	batch, err := batchConstant(row.Batch)
	if err != nil {
		return fmt.Errorf("%s: %w", row.Tool, err)
	}
	order, err := turnOrderConstant(row.TurnOrder)
	if err != nil {
		return fmt.Errorf("%s: %w", row.Tool, err)
	}
	lifecycle, err := lifecycleConstant(row.Lifecycle)
	if err != nil {
		return fmt.Errorf("%s: %w", row.Tool, err)
	}
	b.WriteString("\t")
	b.WriteString(strconv.Quote(row.Tool))
	b.WriteString(": {Owner: ")
	b.WriteString(strconv.Quote(row.Owner))
	b.WriteString(", Reversibility: ")
	b.WriteString(rev)
	b.WriteString(", Batch: ")
	b.WriteString(batch)
	if row.BatchOptInArg != "" {
		b.WriteString(", BatchOptInArg: ")
		b.WriteString(strconv.Quote(row.BatchOptInArg))
	}
	if row.BatchConcurrencyLimit > 0 {
		b.WriteString(", BatchConcurrencyLimit: ")
		b.WriteString(strconv.Itoa(row.BatchConcurrencyLimit))
	}
	if row.BatchSerialWhenArg != "" {
		b.WriteString(", BatchSerialWhenArg: ")
		b.WriteString(strconv.Quote(row.BatchSerialWhenArg))
	}
	b.WriteString(", Order: ")
	b.WriteString(order)
	b.WriteString(", Lifecycle: ")
	b.WriteString(lifecycle)
	b.WriteString(", Capabilities: ")
	b.WriteString(caps)
	if row.AskAllowed {
		b.WriteString(", AskAllowed: true")
	}
	if row.ChunkablePayload {
		b.WriteString(", ChunkablePayload: true")
	}
	if row.SurveyNeutral {
		b.WriteString(", SurveyNeutral: true")
	}
	if row.SessionScope != "" {
		scope, err := sessionScopeConstant(row.SessionScope)
		if err != nil {
			return fmt.Errorf("%s: %w", row.Tool, err)
		}
		b.WriteString(", SessionScope: ")
		b.WriteString(scope)
	}
	if row.SocketArg != "" {
		b.WriteString(", SocketArg: ")
		b.WriteString(strconv.Quote(row.SocketArg))
	}
	if row.BoundedInProcess {
		b.WriteString(", BoundedInProcess: true")
	}
	if row.SecretReferenceSurface != "" {
		surface, err := secretSurfaceConstant(row.SecretReferenceSurface)
		if err != nil {
			return fmt.Errorf("%s: %w", row.Tool, err)
		}
		b.WriteString(", SecretReferenceSurface: ")
		b.WriteString(surface)
	}
	writeStringListField(b, "SecretReferenceArgs", row.SecretReferenceArgs)
	writeStringListField(b, "PaginatedArguments", row.PaginatedArguments)
	if row.KeystrokeArg != "" {
		b.WriteString(", KeystrokeArg: ")
		b.WriteString(strconv.Quote(row.KeystrokeArg))
	}
	writeStringListField(b, "DisplayOnlyArgs", row.DisplayOnlyArgs)
	b.WriteString("},\n")
	return nil
}

func writeStringListField(b *bytes.Buffer, field string, values []string) {
	if len(values) == 0 {
		return
	}
	b.WriteString(", ")
	b.WriteString(field)
	b.WriteString(": []string{")
	for i, value := range values {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(value))
	}
	b.WriteString("}")
}

func renderToolContracts(cfg nativemanifest.Config, retirements map[string]toolRetirement) ([]byte, error) {
	rows := cfg.ToolContractRows()
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-native-tool-contracts. DO NOT EDIT.\n\n")
	b.WriteString("package toolcontract\n\n")
	b.WriteString("var compiledContracts = map[string]Contract{\n")
	for _, row := range rows {
		if err := renderContractRow(&b, row); err != nil {
			return nil, err
		}
	}
	b.WriteString("}\n\n")
	renderToolNames(&b, rows)
	renderCatalogNames(&b, cfg, rows)
	renderToolClasses(&b, cfg, rows)
	b.WriteString("var compiledFamilies = map[string][]string{\n")
	for _, id := range cfg.FamilyIDs() {
		b.WriteString("\t")
		b.WriteString(strconv.Quote(id))
		b.WriteString(": {\n")
		for _, member := range cfg.FamilyMembers(id) {
			b.WriteString("\t\t")
			b.WriteString(strconv.Quote(member))
			b.WriteString(",\n")
		}
		b.WriteString("\t},\n")
	}
	b.WriteString("}\n\n")
	writeToolArgTable(&b, "compiledGrantIdentityNeutralArgs", cfg.GrantIdentityNeutralArgRows())
	writeResourceTools(&b, "compiledResourceImplied", cfg.ResourceImpliedFacts(), cfg.ResourceImpliedTools)
	writeResourceTools(&b, "compiledResourceLaunchers", cfg.ResourceImpliedFacts(), cfg.ResourceLaunchers)
	fmt.Fprintf(&b, "var compiledWorkerControls = %#v\n\n", cfg.WorkerControls)
	b.WriteString("// Content mutations include host-produced tools without contract rows.\n")
	b.WriteString("var compiledMutatesContent = map[string]struct{}{\n")
	for _, tool := range cfg.ContentMutatingTools() {
		b.WriteString("\t")
		b.WriteString(strconv.Quote(tool))
		b.WriteString(": {},\n")
	}
	b.WriteString("}\n\n")
	b.WriteString("// Unlisted tools are unclassified; declared \"none\" tools have no path capability.\n")
	b.WriteString("var compiledMultiRoot = map[string]MultiRootCapability{\n")
	multiRoot := cfg.MultiRootTools()
	tools := make([]string, 0, len(multiRoot))
	for tool := range multiRoot {
		tools = append(tools, tool)
	}
	sort.Strings(tools)
	for _, tool := range tools {
		ident, err := multiRootIdent(multiRoot[tool])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", tool, err)
		}
		b.WriteString("\t")
		b.WriteString(strconv.Quote(tool))
		b.WriteString(": MultiRoot")
		b.WriteString(ident)
		b.WriteString(",\n")
	}
	b.WriteString("}\n\n")
	b.WriteString("// Retired tools whose successor is content rather than a call.\n")
	b.WriteString("var compiledRetiredToContent = map[string]string{\n")
	retired := make([]string, 0, len(cfg.RetiredToContentContract))
	for tool := range cfg.RetiredToContentContract {
		retired = append(retired, tool)
	}
	sort.Strings(retired)
	for _, tool := range retired {
		b.WriteString("\t")
		b.WriteString(strconv.Quote(tool))
		b.WriteString(": ")
		b.WriteString(strconv.Quote(cfg.RetiredToContentContract[tool]))
		b.WriteString(",\n")
	}
	b.WriteString("}\n\n")
	renderRetirements(&b, retirements)
	b.WriteString("\n// Command operations nothing can run any more.\n")
	b.WriteString("var compiledRetiredOperations = map[string]bool{\n")
	for _, operation := range slices.Sorted(maps.Keys(cfg.CommandActivity.Retired.Operations)) {
		b.WriteString("\t" + strconv.Quote(operation) + ": true,\n")
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}

// multiRootIdent maps a capability id to its Go constant suffix.
func multiRootIdent(capability string) (string, error) {
	switch capability {
	case "none":
		return "None", nil
	case "path":
		return "PathConsume", nil
	case "discovery":
		return "Discovery", nil
	case "command":
		return "Command", nil
	default:
		return "", fmt.Errorf("unknown multi-root capability %q", capability)
	}
}

func capabilitiesConstant(values []string) (string, error) {
	if len(values) == 0 {
		return "0", nil
	}
	constants := make([]string, 0, len(values))
	for _, value := range values {
		ident, ok := capabilityIdent(value)
		if !ok {
			return "", fmt.Errorf("unknown execution capability %q", value)
		}
		constants = append(constants, ident)
	}
	return strings.Join(constants, " | "), nil
}

func capabilityIdent(value string) (string, bool) {
	switch value {
	case "host_resource":
		return "CapabilityHostResource", true
	case "socket":
		return "CapabilitySocket", true
	case "process_control":
		return "CapabilityProcessControl", true
	case "credential_store":
		return "CapabilityCredentialStore", true
	case "host_execution":
		return "CapabilityHostExecution", true
	case "direct_ip":
		return "CapabilityDirectIP", true
	case "local_listen":
		return "CapabilityLocalListen", true
	case "loopback_connect":
		return "CapabilityLoopbackConnect", true
	case "terminal_capture":
		return "CapabilityTerminalCapture", true
	case "write_root":
		return "CapabilityWriteRoot", true
	case "read_path":
		return "CapabilityReadPath", true
	case "package_execution":
		return "CapabilityPackageExecution", true
	case "file_change":
		return "CapabilityFileChange", true
	case "held_terminal_input":
		return "CapabilityHeldTerminalInput", true
	default:
		return "", false
	}
}

func reversibilityConstant(value string) (string, error) {
	switch value {
	case "", nativemanifest.TierReversible:
		return "ReversibilityReversible", nil
	case nativemanifest.TierRecoverable:
		return "ReversibilityRecoverable", nil
	case nativemanifest.TierIrreversible:
		return "ReversibilityIrreversible", nil
	default:
		return "", fmt.Errorf("unknown reversibility %q", value)
	}
}

func turnOrderConstant(value string) (string, error) {
	switch value {
	case "", nativemanifest.TurnOrderNormal:
		return "TurnOrderNormal", nil
	case nativemanifest.TurnOrderTerminal:
		return "TurnOrderTerminal", nil
	default:
		return "", fmt.Errorf("unknown turn_order %q", value)
	}
}

func batchConstant(value string) (string, error) {
	switch value {
	case "", nativemanifest.BatchSerial:
		return "BatchSerial", nil
	case nativemanifest.BatchShared:
		return "BatchShared", nil
	case nativemanifest.BatchSameTool:
		return "BatchSameTool", nil
	default:
		return "", fmt.Errorf("unknown batch %q", value)
	}
}

func sessionScopeConstant(value string) (string, error) {
	switch value {
	case "":
		return "SessionScopeAny", nil
	case "worker_child":
		return "SessionScopeWorkerChild", nil
	case "addressed_session":
		return "SessionScopeAddressed", nil
	default:
		return "", fmt.Errorf("unknown session_scope %q", value)
	}
}

func secretSurfaceConstant(value string) (string, error) {
	switch value {
	case nativemanifest.SecretSurfaceCommand:
		return "SecretSurfaceCommand", nil
	case nativemanifest.SecretSurfaceTerminal:
		return "SecretSurfaceTerminal", nil
	case nativemanifest.SecretSurfaceFile:
		return "SecretSurfaceFile", nil
	case nativemanifest.SecretSurfaceHTTPRequest:
		return "SecretSurfaceHTTPRequest", nil
	default:
		return "", fmt.Errorf("unknown secret_reference_surface %q", value)
	}
}

func lifecycleConstant(value string) (string, error) {
	switch value {
	case nativemanifest.LifecycleReadOnly:
		return "LifecycleReadOnly", nil
	case nativemanifest.LifecycleDBTransaction:
		return "LifecycleDBTransaction", nil
	case nativemanifest.LifecycleJournaledMutation:
		return "LifecycleJournaledMutation", nil
	case nativemanifest.LifecycleDurableJob:
		return "LifecycleDurableJob", nil
	case nativemanifest.LifecycleEffectAttempt:
		return "LifecycleEffectAttempt", nil
	case nativemanifest.LifecycleEphemeralControl:
		return "LifecycleEphemeralControl", nil
	default:
		return "", fmt.Errorf("unknown lifecycle %q", value)
	}
}

func writeGoSlice(b *bytes.Buffer, name string, tools []string) {
	b.WriteString("\t")
	b.WriteString(name)
	b.WriteString(" = []string{")
	if len(tools) == 0 {
		b.WriteString("}\n")
		return
	}
	b.WriteString("\n")
	for _, tool := range tools {
		b.WriteString("\t\t")
		b.WriteString(strconv.Quote(tool))
		b.WriteString(",\n")
	}
	b.WriteString("\t}\n")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func writeToolArgTable(b *bytes.Buffer, name string, rows []nativemanifest.ToolArgRow) {
	b.WriteString("var " + name + " = map[string][]string{\n")
	for _, row := range rows {
		b.WriteString("\t")
		b.WriteString(strconv.Quote(row.Tool))
		b.WriteString(": {\n")
		for _, arg := range row.Args {
			b.WriteString("\t\t")
			b.WriteString(strconv.Quote(arg))
			b.WriteString(",\n")
		}
		b.WriteString("\t},\n")
	}
	b.WriteString("}\n\n")
}

func writeResourceTools(b *bytes.Buffer, table string, facts []string, tools func(fact string) []string) {
	b.WriteString("var " + table + " = map[string][]string{\n")
	for _, fact := range facts {
		b.WriteString("\t" + strconv.Quote(fact) + ": {\n")
		for _, tool := range tools(fact) {
			b.WriteString("\t\t" + strconv.Quote(tool) + ",\n")
		}
		b.WriteString("\t},\n")
	}
	b.WriteString("}\n\n")
}
