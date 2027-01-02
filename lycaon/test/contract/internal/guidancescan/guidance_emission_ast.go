package guidancescan

// AST inventory for agent-feedback emission sites.

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/testcorpus"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var HintCodeShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]+$`)

// guidanceEmissionScan is the live inventory of agent-feedback emission sites.
type guidanceEmissionScan struct {
	// FormatCalls maps hint code → file:line sites (.Format / FormatCoordinatorNudge).
	FormatCalls map[string][]string
	// HintCodeRefs maps registered hint code → file:line sites (string literals in production code).
	HintCodeRefs map[string][]string
	// QueuePendingTextSites lists production call sites of QueuePendingText.
	QueuePendingTextSites []string
	// GroundingNudgeMessageField lists ErrGroundingNudge literals that set Message (forbidden).
	GroundingNudgeMessageField []string
	// InlineCodeNudgeLiterals lists "Code: FOO — …" string literals in coordinator packages.
	InlineCodeNudgeLiterals []string
}

type guidanceEmissionCacheEntry struct {
	once sync.Once
	scan *guidanceEmissionScan
	err  error
}

var guidanceEmissionCache sync.Map // abs lycaon root → *guidanceEmissionCacheEntry

// ScanGuidanceEmission returns the cached emission inventory for lycaonRoot.
func ScanGuidanceEmission(lycaonRoot string) (*guidanceEmissionScan, error) {
	abs, err := filepath.Abs(lycaonRoot)
	if err != nil {
		return nil, err
	}
	raw, _ := guidanceEmissionCache.LoadOrStore(abs, &guidanceEmissionCacheEntry{})
	entry := raw.(*guidanceEmissionCacheEntry)
	entry.once.Do(func() {
		entry.scan, entry.err = buildGuidanceEmissionScan(abs)
	})
	return entry.scan, entry.err
}

func buildGuidanceEmissionScan(lycaonRoot string) (*guidanceEmissionScan, error) {
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		return nil, err
	}
	registered := make(map[string]bool, len(cfg.HintCodes))
	for code := range cfg.HintCodes {
		registered[code] = true
	}
	corp, err := contractcheck.LoadGoASTCorpus(lycaonRoot)
	if err != nil {
		return nil, err
	}
	out := &guidanceEmissionScan{
		FormatCalls:  make(map[string][]string),
		HintCodeRefs: make(map[string][]string),
	}
	for _, gf := range corp.Files() {
		rel := gf.Rel
		isTest := gf.IsTest
		fset := corp.Fset
		ast.Inspect(gf.AST, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.CallExpr:
				if !isTest {
					recordFormatCall(out, fset, rel, node)
				}
				recordQueuePendingText(out, fset, rel, isTest, node)
			case *ast.CompositeLit:
				recordGroundingNudgeMessage(out, fset, rel, isTest, node)
			case *ast.BasicLit:
				recordInlineCodeLiteral(out, fset, rel, isTest, node)
				recordHintCodeLiteralRef(out, fset, rel, isTest, registered, node)
			}
			return true
		})
	}
	return out, nil
}

func recordFormatCall(out *guidanceEmissionScan, fset *token.FileSet, rel string, call *ast.CallExpr) {
	code, ok := formatCallHintCode(call)
	if !ok {
		return
	}
	pos := fset.Position(call.Pos())
	site := rel + ":" + strconv.Itoa(pos.Line)
	out.FormatCalls[code] = guidanceAppendUnique(out.FormatCalls[code], site)
}

var (
	coordinatorNudgeCodeArgIdx = singleStringParamIndex(reflect.TypeOf(guidance.FormatCoordinatorNudge), 0)
	rejectFormatterCodeArgIdx  = singleStringParamIndex(reflect.TypeOf((*guidance.StaticRejectFormatter).Format), 1)
)

// singleStringParamIndex returns the call-site argument index of the unique
// string parameter of fnType, skipping skipLeading leading parameters (such as
// a method receiver).
func singleStringParamIndex(fnType reflect.Type, skipLeading int) int {
	if fnType == nil || fnType.Kind() != reflect.Func {
		panic("guidancescan: expected function type")
	}
	found := -1
	for i := skipLeading; i < fnType.NumIn(); i++ {
		if fnType.In(i).Kind() == reflect.String {
			if found >= 0 {
				panic("guidancescan: ambiguous string parameters in " + fnType.String())
			}
			found = i - skipLeading
		}
	}
	if found < 0 {
		panic("guidancescan: no string parameter in " + fnType.String())
	}
	return found
}

func formatCallHintCode(call *ast.CallExpr) (string, bool) {
	var argIdx int
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		switch fn.Sel.Name {
		case "FormatCoordinatorNudge":
			argIdx = coordinatorNudgeCodeArgIdx
		case "Format":
			if !isRejectFormatterSelector(fn.X) {
				return "", false
			}
			argIdx = rejectFormatterCodeArgIdx
		default:
			return "", false
		}
	case *ast.Ident:
		if fn.Name != "FormatCoordinatorNudge" {
			return "", false
		}
		argIdx = coordinatorNudgeCodeArgIdx
	default:
		return "", false
	}
	if argIdx < 0 || len(call.Args) <= argIdx {
		return "", false
	}
	code := contractcheck.AstStringLit(call.Args[argIdx])
	if !HintCodeShape.MatchString(code) {
		return "", false
	}
	return code, true
}

func isRejectFormatterSelector(x ast.Expr) bool {
	switch e := x.(type) {
	case *ast.Ident:
		switch e.Name {
		case "f", "rejectFmt", "RejectFmt", "formatter", "RejectFormatter":
			return true
		}
	case *ast.SelectorExpr:
		switch e.Sel.Name {
		case "RejectFmt", "rejectFmt":
			return true
		}
	}
	return false
}

func recordQueuePendingText(out *guidanceEmissionScan, fset *token.FileSet, rel string, isTest bool, call *ast.CallExpr) {
	name := contractcheck.CallFuncName(call.Fun)
	if name != "QueuePendingText" {
		return
	}
	if isTest {
		return
	}
	pos := fset.Position(call.Pos())
	out.QueuePendingTextSites = append(out.QueuePendingTextSites, rel+":"+strconv.Itoa(pos.Line))
}

func recordGroundingNudgeMessage(out *guidanceEmissionScan, fset *token.FileSet, rel string, isTest bool, lit *ast.CompositeLit) {
	if isTest {
		return
	}
	typeName := contractcheck.CompositeLitTypeName(lit.Type)
	if typeName != "ErrGroundingNudge" {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Message" {
			continue
		}
		if contractcheck.AstStringLit(kv.Value) == "" {
			continue
		}
		pos := fset.Position(kv.Pos())
		out.GroundingNudgeMessageField = append(out.GroundingNudgeMessageField, rel+":"+strconv.Itoa(pos.Line))
	}
}

func recordInlineCodeLiteral(out *guidanceEmissionScan, fset *token.FileSet, rel string, isTest bool, lit *ast.BasicLit) {
	if isTest || lit.Kind != token.STRING {
		return
	}
	if !strings.HasPrefix(rel, "internal/session/") &&
		!strings.HasPrefix(rel, "internal/coordinator/") {
		return
	}
	val := contractcheck.AstStringLit(lit)
	if !strings.Contains(val, "Code:") {
		return
	}
	// Ad-hoc one-line nudges: "Code: FOO — prose" or "Code: FOO - prose"
	if !strings.Contains(val, "—") && !strings.Contains(val, " - ") {
		return
	}
	pos := fset.Position(lit.Pos())
	out.InlineCodeNudgeLiterals = append(out.InlineCodeNudgeLiterals, rel+":"+strconv.Itoa(pos.Line))
}

func recordHintCodeLiteralRef(
	out *guidanceEmissionScan,
	fset *token.FileSet,
	rel string,
	isTest bool,
	registered map[string]bool,
	lit *ast.BasicLit,
) {
	if isTest || lit.Kind != token.STRING {
		return
	}
	if !strings.HasPrefix(rel, "internal/") {
		return
	}
	code := contractcheck.AstStringLit(lit)
	if !registered[code] {
		return
	}
	pos := fset.Position(lit.Pos())
	out.HintCodeRefs[code] = guidanceAppendUnique(out.HintCodeRefs[code], rel+":"+strconv.Itoa(pos.Line))
}

func (s *guidanceEmissionScan) HasEmissionSite(code string) bool {
	if len(s.FormatCalls[code]) > 0 || len(s.HintCodeRefs[code]) > 0 {
		return true
	}
	return false
}

// ScanInlineEnvelopeHintConsts finds `const fooHint = "long prose"` patterns in tool envelope packages.
func ScanInlineEnvelopeHintConsts(lycaonRoot string) ([]string, error) {
	corp, err := contractcheck.SourceLoader.Load(lycaonRoot, testcorpus.Options{Extensions: []string{".go"}})
	if err != nil {
		return nil, err
	}
	var sites []string
	for _, f := range corp.Files() {
		if strings.HasSuffix(f.Rel, "_test.go") {
			continue
		}
		if !strings.HasPrefix(f.Rel, "internal/scan/") && !strings.HasPrefix(f.Rel, "internal/repomap/") {
			continue
		}
		for _, line := range strings.Split(f.Text(), "\n") {
			trim := strings.TrimSpace(line)
			if !strings.HasPrefix(trim, "const ") || !strings.Contains(trim, "Hint = \"") {
				continue
			}
			if strings.Contains(trim, "HintCode") {
				continue
			}
			sites = append(sites, f.Rel+": "+trim)
		}
	}
	sort.Strings(sites)
	return sites, nil
}

func guidanceAppendUnique(slice []string, v string) []string {
	for _, s := range slice {
		if s == v {
			return slice
		}
	}
	return append(slice, v)
}
