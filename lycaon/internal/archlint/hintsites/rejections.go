package hintsites

import (
	"go/ast"
	"slices"
	"strings"
)

// rejectionSources collects code sources at known refusal boundaries, including
// typed intermediates passed to the host. It does not infer runtime reach.
type rejectionSources struct {
	values []string
	tables map[string][]string
	sites  []candidate
}

// TrackRejections enables checking rejection sources while visiting files.
func (i *Inventory) TrackRejections() {
	i.rejections = &rejectionSources{tables: map[string][]string{}}
}

// MissingRejections lists codes with no known rejection source.
func (i *Inventory) MissingRejections(codes []string) []string {
	active := map[string]bool{}
	record := func(v string) {
		if table, ok := strings.CutPrefix(v, "#"); ok {
			for _, item := range i.rejections.tables[table] {
				active[i.resolve(item)] = true
			}
			return
		}
		active[i.resolve(v)] = true
	}
	for _, site := range i.rejections.sites {
		if i.owner(site.owner) == site.sink.owner {
			for _, v := range site.values {
				record(v)
			}
		}
	}
	for _, v := range i.rejections.values {
		record(v)
	}
	var missing []string
	for _, code := range codes {
		if !active[code] {
			missing = append(missing, code)
		}
	}
	slices.Sort(missing)
	return missing
}

// Helpers forwarding refusal codes into typed host errors. Include the
// concrete package or receiver and the argument slot for each boundary.
var refusalArgs = map[string][]sink{
	"RejectInvalidArguments":    {{"toolrejection", 0, false}},
	"FormatDecisionReject":      {{"toolrejection", 0, false}},
	"Reject":                    {{"browserengine", 0, false}, {"tools/safecmd", 0, false}},
	"assetReject":               {{"browser", 0, false}},
	"askUserReject":             {{"workflow/inputs", 0, false}},
	"callCwdReject":             {{"tools/projectpaths", 1, false}},
	"assertMutationFileSource":  {{"tools/native", 6, false}, {"tools/native", 7, false}, {"tools/native", 8, false}},
	"parseFilePairs":            {{"tools/native", 3, false}},
	"resolve":                   {{"tools/native.chownPolicy", 3, false}},
	"refusedResult":             {{"tools/native/command", 0, false}},
	"writeHostRefusal":          {{"tools/native/command", 3, false}},
	"rejectSubmitVerdict":       {{"workflow/review", 1, false}},
	"reject":                    {{"worker.MergeService", 1, false}, {"worker.AnswerDecisionService", 0, false}, {"worker.CancelService", 1, false}},
	"rejectToolOccurrence":      {{"coordinator/promptloop.toolInvocations", 4, false}},
	"isolationCheckpointReject": {{"toolexecution", 0, false}},
	"approvalRefusalReject":     {{"toolexecution", 0, false}},
	"pathPreflightReject":       {{"toolexecution", 5, false}},
	"parsePortCapability":       {{"capabilityrequest", 3, false}},
}

func (s *source) refusal(node ast.Node) {
	r := s.inventory.rejections
	switch n := node.(type) {
	case *ast.CallExpr:
		for _, site := range refusalArgs[callName(n)] {
			if site.arg < len(n.Args) {
				r.sites = append(r.sites, candidate{site, s.callOwner(n, site), s.value(n.Args[site.arg])})
			}
		}
	case *ast.CompositeLit:
		s.refusalLiteral(n)
	case *ast.AssignStmt:
		if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
			switch s.qualified(n.Lhs[0]) {
			case "guidance.VerdictGroundingEval.Code", "tooloutput.WireSpillOutcome.RejectCode":
				s.refusalValue(n.Rhs[0])
			}
		}
	case *ast.ReturnStmt:
		if len(n.Results) > 0 && s.returnsCode {
			s.refusalValue(n.Results[0])
		}
	case *ast.ValueSpec:
		s.refusalTable(n)
	}
}

// Only typed intermediates forwarded to the refusal channel count here.
// An engine diagnostic alone (e.g. a malformed search pattern reported
// on stderr) need not reach a policy at all.
func (s *source) refusalLiteral(n *ast.CompositeLit) {
	field := "Code"
	switch s.qualified(n.Type) {
	case "toolcontract.ProducerResult":
		field = "StopCode"
	case "toolrejection.ToolReject", "scan.CompareReject", "scan.DrilldownReject",
		"browserengine.RejectError", "pythonruntime.TerminalStop", "commandsurface.SyntaxDiagnostic",
		"progress.MutationRejection", "commandprogram.ExpansionError", "scan.PackReject",
		"watch.ValidationError", "workflow/runstate.VerdictRepair":
	default:
		return
	}
	for _, pair := range n.Elts {
		kv, ok := pair.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == field {
			s.refusalValue(kv.Value)
		}
	}
}

func (s *source) refusalTable(n *ast.ValueSpec) {
	r := s.inventory.rejections
	if s.locals != nil || len(n.Values) != 1 || len(n.Names) != 1 {
		return
	}
	lit, ok := n.Values[0].(*ast.CompositeLit)
	if !ok {
		return
	}
	switch typ := lit.Type.(type) {
	case *ast.MapType:
		name := s.pkg + "." + n.Names[0].Name
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				r.tables[name] = append(r.tables[name], s.value(kv.Value)...)
			}
		}
	case *ast.ArrayType:
		// LookupRejection consults only this package-level registry. Observation
		// dispositions and arbitrary arrays of the same type are not refusals.
		if s.pkg != "isolation" || n.Names[0].Name != "outcomes" || s.qualified(typ.Elt) != "isolation.Outcome" {
			return
		}
		for _, elt := range lit.Elts {
			item, ok := elt.(*ast.CompositeLit)
			if !ok || len(item.Elts) != 2 {
				continue
			}
			switch s.qualified(item.Elts[1]) {
			case "isolation.DispositionRetry", "isolation.DispositionHumanDecision", "isolation.DispositionControlPlane":
				s.refusalValue(item.Elts[0])
			}
		}
	}
}

func (s *source) refusalValue(e ast.Expr) {
	if c, ok := e.(*ast.CallExpr); ok && callName(c) == "string" && len(c.Args) == 1 {
		e = c.Args[0]
	}
	r := s.inventory.rejections
	r.values = append(r.values, s.value(e)...)
}

func (s *source) refusalReturn(d *ast.FuncDecl) bool {
	owner := s.pkg
	if d.Recv != nil {
		owner = s.qualified(d.Recv.List[0].Type)
	}
	switch owner + "." + d.Name.Name {
	case "tooloutput.ClassifyEmitReject", "mcp.declaredMCPRejectCode", "toolrejection.coordinatorScopeRejectCode", "scratchexport.ErrorCode", "git.MergeConflictError.Code", "gitexec.SigningUnsupportedError.Code", "gitexec.UnsafeRepoConfigError.Code", "git.OperationError.Code", "toolexecution.capabilityReviewDenialCodeAndPath", "toolexecution.localPortDenialCode":
		return true
	}
	return false
}
