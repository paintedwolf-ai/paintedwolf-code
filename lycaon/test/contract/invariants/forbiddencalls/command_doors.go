package forbiddencalls

import (
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const toolsPkg = "github.com/lycaon/lycaon/internal/tools"

var commandExternalStartPkgs = []string{"github.com/lycaon/lycaon/internal/exec", "os/exec"}

// readCreditMethods are the methods of EditorDocuments that credit a read.
func readCreditMethods(r *invariants.Run) []invariants.Identity {
	documents, ok := r.TypedPackage("internal/tools").Types.Scope().Lookup("EditorDocuments").Type().Underlying().(*types.Interface)
	if !ok {
		r.Fatalf("tools.EditorDocuments is not an interface")
	}
	var out []invariants.Identity
	for method := range documents.Methods() {
		if strings.HasPrefix(method.Name(), "RememberAgentRead") {
			out = append(out, invariants.Identity{Pkg: toolsPkg, Recv: "EditorDocuments", Name: method.Name()})
		}
	}
	r.Expect(len(out), "methods that credit a read")
	return out
}

var commandDoors = []invariants.Invariant{{
	Name:  "command-files-belong-to-the-directory-frame",
	Claim: "Evaluation ports cannot retain file operations beside dispatch because a child can change directory independently.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandEvaluatorDir, "EvaluationPorts"),
		invariants.Decl(commandEvaluatorDir, "FrameFiles"),
		invariants.Decl(commandEvaluatorDir, "FileIO"),
	},
	Check: checkCommandFilePorts,
}, {
	Name:  "command-session-database-proof-owner",
	Claim: "A database batch proves that its command may reach the session database, so only the operation that authorizes the database seals one.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/toolcontract", "BoundDatabaseBatch"),
		invariants.Func("internal/toolhost", "databaseOperation"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/toolhost/command_database.go:databaseOperation", Reason: "authorizes the database before it seals the batch"},
	},
	Check: func(r *invariants.Run) {
		const proofPkg = "github.com/lycaon/lycaon/internal/toolcontract"
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			if !f.Imports(proofPkg) {
				continue
			}
			if f.DotImports(proofPkg) {
				r.ReportAt(f.Syntax().Name.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "dot-imports the package that seals database batches")
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "seals a session database batch outside databaseOperation")
			}, invariants.Identity{Pkg: proofPkg, Name: "BoundDatabaseBatch"})
		}
	},
}, {
	Name:  "command-managed-operand-routing",
	Claim: "Command dispatch alone asks whether an operand names a managed device, so evaluation has one routing decision.",
	Anchors: []invariants.Anchor{
		invariants.Decl(commandEvaluatorDir, "OperandRouting.DeviceOperand"),
		invariants.Func(commandEvaluatorDir, "frame.dispatch"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/evaluate_simple.go:frame.dispatch", Reason: "routes the operand before it runs the command"},
	},
	Check: func(r *invariants.Run) {
		requireCommandMethodBoundary(r, commandEvaluatorDir, "OperandRouting", "DeviceOperand", commandEvaluatorDir, "frame.dispatch")
	},
}, {
	Name:  "command-external-starts-through-launch-door",
	Claim: "External command stages launch through ExternalStages.Launch to preserve execution policy.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/tools/native/command", "ExternalStages.Launch"),
		invariants.Func("internal/exec", "StartPipelineAsync"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_external.go:ExternalStages.Launch", Reason: "verifies launch inputs and confinement before dispatch"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_external.go:ExternalStages.Installed", Reason: "looks a program up with the launch environment and starts nothing"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_external.go:programEnvironment", Reason: "reads the environment a launch would have, for shell expansion"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_external.go:materializeExternalArgv", Reason: "creates the pipes that Launch then passes to the process"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/package_boundary.go:agentCommandLaunch", Reason: "builds the launch plan that Launch and terminal capture start under"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/command_snapshot_capture.go:newSnapshotCapture", Reason: "checks the names in a requested environment"},
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/command_not_found.go:resolvableNeighbours", Reason: "lists programs on PATH with a similar name for the rejection"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/tools/native/command") {
			for _, spec := range f.Syntax().Imports {
				if spec.Name == nil || spec.Name.Name != "." {
					continue
				}
				path, err := strconv.Unquote(spec.Path.Value)
				for _, pkg := range commandExternalStartPkgs {
					if err == nil && path == pkg {
						r.ReportAt(spec.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "dot-imports %s: external process starts must route through ExternalStages.Launch", pkg)
					}
				}
			}
			for _, pkg := range commandExternalStartPkgs {
				r.PackageRefs(f, f.Syntax(), pkg, func(ref invariants.Reference) {
					if ref.ObjKind == invariants.ObjFunc {
						r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "uses %s outside ExternalStages.Launch; if it starts no process, exempt this function and say what it does", ref.Object)
					}
				})
			}
		}
	},
}, {
	Name:  "command-read-credit-through-delivery-bridge",
	Claim: "Only delivery helpers may credit editor reads so undelivered content never changes the read base.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/tools", "RememberCommandSourceDeliveries"),
		invariants.Decl("internal/tools", "EditorDocuments"),
	},
	Check: func(r *invariants.Run) {
		credits := readCreditMethods(r)
		for _, pkg := range r.TypedPackages("internal/commandprogram", "internal/tools/native/command") {
			for _, f := range pkg.Files {
				r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "uses %s directly: Portable Command read credit must route through the tools delivery helpers", ref.Object)
				}, credits...)
			}
		}
	},
}}

func checkCommandFilePorts(r *invariants.Run) {
	scope := r.TypedPackage(commandEvaluatorDir).Types.Scope()
	fields := func(name string) *types.Struct {
		s, ok := scope.Lookup(name).Type().Underlying().(*types.Struct)
		if !ok {
			r.Fatalf("commandprogram.%s is not a struct", name)
		}
		return s
	}
	var operations []*types.Interface
	for _, name := range []string{"FrameFiles", "FileIO"} {
		for field := range fields(name).Fields() {
			if op, ok := field.Type().Underlying().(*types.Interface); ok {
				operations = append(operations, op)
			}
		}
	}
	r.Expect(len(operations), "frame file operations")
	fileAccess := func(t types.Type) bool {
		for _, op := range operations {
			if types.Implements(t, op) || types.Implements(types.NewPointer(t), op) {
				return true
			}
		}
		return false
	}
	for field := range fields("EvaluationPorts").Fields() {
		t := field.Type()
		if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if fileAccess(t) || types.Identical(t, scope.Lookup("FrameFiles").Type()) || types.Identical(t, scope.Lookup("FileIO").Type()) {
			r.ReportAt(field.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "EvaluationPorts." + field.Name()}, "obtain file operations from the current dispatch frame")
		}
	}
}

// Include the receiver: a sibling dispatcher with a Launch method is not
// the external stage launcher.
func commandSite(f *invariants.GoFile, pos token.Pos) string {
	if fn := f.EnclosingFunc(pos); fn != nil {
		return f.Rel + ":" + invariants.FuncName(fn)
	}
	return f.Site(pos)
}
