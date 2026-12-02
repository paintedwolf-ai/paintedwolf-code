package toolexecution

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"mvdan.cc/sh/v3/syntax"
)

func argsWithoutSecretUse(args map[string]any) map[string]any {
	if _, present := args["secret_use"]; !present {
		return args
	}
	filtered := make(map[string]any, len(args)-1)
	for k, v := range args {
		if k != "secret_use" {
			filtered[k] = v
		}
	}
	return filtered
}

func staticShellWord(word *syntax.Word) (string, bool) {
	if word == nil {
		return "", false
	}
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}

func uniqueHTTPOriginExample(args map[string]any) string {
	command, _ := args["command"].(string)
	if strings.TrimSpace(command) == "" {
		return ""
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return ""
	}
	specs, err := compiledAlternativeSpecs()
	if err != nil {
		return ""
	}
	curlSpec, ok := specs["curl"]
	if !ok {
		return ""
	}
	var found string
	ambiguous := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if ambiguous {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		name, static := staticShellWord(call.Args[0])
		if !static || name != "curl" {
			return true
		}
		fields := make(commandprogram.Fields, len(call.Args))
		for i, w := range call.Args {
			if text, ok := staticShellWord(w); ok {
				fields[i] = commandprogram.Field{Value: text}
			} else {
				fields[i] = commandprogram.Field{Value: "__dynamic__"}
			}
		}
		bound, err := (commandprogram.CatalogBinder{}).Bind(curlSpec, fields)
		if err != nil {
			ambiguous = true
			return false
		}
		for _, operand := range bound.Operands() {
			if operand.Value == "__dynamic__" {
				ambiguous = true
				return false
			}
			parsed, err := outboundhttp.NormalizeURL(operand.Value)
			if err != nil || parsed.Host == "" {
				ambiguous = true
				return false
			}
			origin := parsed.Scheme + "://" + parsed.Host
			if found == "" {
				found = origin
			} else if found != origin {
				ambiguous = true
				return false
			}
		}
		return true
	})
	if ambiguous {
		return ""
	}
	return found
}

func classifyInvalidSecretUseService(raw any) (string, *url.URL) {
	address, ok := raw.(string)
	if !ok || len(address) > 1024 {
		return "unparseable", nil
	}
	if secretmatch.ContainsReferenceToken(address) {
		return "reference", nil
	}
	declared, parseErr := url.Parse(address)
	if parseErr != nil {
		return "unparseable", nil
	}
	if declared.User != nil {
		return "has_credentials", nil
	}
	scheme := strings.ToLower(declared.Scheme)
	if scheme != "http" && scheme != "https" {
		return "not_http", nil
	}
	if declared.Host == "" {
		return "unparseable", nil
	}
	if declared.Fragment != "" || declared.ForceQuery || declared.RawQuery != "" ||
		(declared.Path != "" && declared.Path != "/") {
		return "has_path", nil
	}
	target, err := outboundhttp.NormalizeURL(address)
	if err != nil {
		return "unparseable", nil
	}
	if target.User != nil {
		return "has_credentials", nil
	}
	if target.RawQuery != "" || target.Fragment != "" || (target.Path != "" && target.Path != "/") {
		return "has_path", nil
	}
	if port := target.Port(); port != "" {
		parsed, err := strconv.ParseUint(port, 10, 16)
		if err != nil || parsed == 0 {
			return "unparseable", nil
		}
	}
	return "", target
}

// secret_use declares reviewed recipients for setup and later HTTP requests.
func parseSecretUse(tool string, contract toolcontract.Contract, args map[string]any) (*secretUseDeclaration, error) {
	return parseSecretUseWithBindings(tool, contract, args, nil)
}

func commandUsesBoundSecretVariable(args map[string]any, bindings map[string]string) bool {
	if len(bindings) == 0 {
		return false
	}
	command, _ := args["command"].(string)
	if strings.TrimSpace(command) == "" {
		return false
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return false
	}
	found := false
	syntax.Walk(file, func(node syntax.Node) bool {
		if found {
			return false
		}
		pe, ok := node.(*syntax.ParamExp)
		if ok && pe.Param != nil {
			if _, bound := bindings[pe.Param.Value]; bound {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func parseSecretUseWithBindings(tool string, contract toolcontract.Contract, args map[string]any, bindings map[string]string) (*secretUseDeclaration, error) {
	raw, present := args["secret_use"]
	if !present {
		return nil, nil
	}
	invalid := func(reason string) error {
		return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"tool": tool, "reason": reason})
	}
	if !contract.AcceptsSecretUse() {
		return nil, invalid("secret_use is only available on command and terminal tools")
	}
	request, ok := raw.(map[string]any)
	if !ok || len(request) != 1 {
		return nil, invalid("secret_use requires a services array")
	}
	services, ok := request["services"].([]any)
	if !ok || len(services) == 0 || len(services) > 8 {
		return nil, invalid("secret_use.services requires 1 to 8 HTTP origins")
	}
	hasSecret := secretcap.ReferenceUseInSlots(argsWithoutSecretUse(args), nil).Complete || commandUsesBoundSecretVariable(args, bindings)
	if !hasSecret {
		return nil, toolrejection.RejectInvalidArguments("SECRET_USE_WITHOUT_REFERENCE", map[string]any{"field": "secret_use"})
	}
	var recipients []secretmatch.Recipient
	var connectPorts []uint16
	loopback := true
	for i, service := range services {
		kind, target := classifyInvalidSecretUseService(service)
		if kind != "" {
			data := map[string]any{
				"tool":                  tool,
				"field":                 fmt.Sprintf("secret_use.services[%d]", i),
				"secret_use_entry_kind": kind,
			}
			if example := uniqueHTTPOriginExample(args); example != "" {
				data["secret_use_origin_example"] = example
			}
			return nil, toolrejection.RejectInvalidArguments("SECRET_USE_SERVICE_INVALID", data)
		}
		id, label := secretmatch.HTTPDestination(target)
		recipients = append(recipients, secretmatch.Recipient{
			ID: id, Label: label, Surface: secretmatch.SurfaceHTTPRequest, Kind: secretmatch.DestinationService,
		})
		if !egress.SyntacticLoopback(target.Hostname()) {
			loopback = false
			continue
		}
		port := outboundhttp.DefaultPort(target.Scheme)
		if target.Port() != "" {
			explicit, _ := strconv.ParseUint(target.Port(), 10, 16)
			port = uint16(explicit)
		}
		connectPorts = append(connectPorts, port)
	}
	canonical, err := secretmatch.CanonicalRecipients(recipients)
	if err != nil {
		return nil, invalid(err.Error())
	}
	slices.Sort(connectPorts)
	return &secretUseDeclaration{recipients: canonical, connectPorts: slices.Compact(connectPorts), loopback: loopback}, nil
}

type secretUseContextKey struct{}

type secretUseDeclaration struct {
	recipients   []secretmatch.Recipient
	connectPorts []uint16
	// loopback is true when every declared service is reached over loopback.
	loopback bool
}

func withSecretUse(ctx context.Context, declaration *secretUseDeclaration) context.Context {
	return context.WithValue(ctx, secretUseContextKey{}, declaration)
}

func secretUseFrom(ctx context.Context) []secretmatch.Recipient {
	declaration, _ := ctx.Value(secretUseContextKey{}).(*secretUseDeclaration)
	if declaration == nil {
		return nil
	}
	return declaration.recipients
}

// argvSecretRecipientsLocal reports whether a process handoff stays on this
// machine: the process is the chat's own, and every service it was declared to
// pass the value to is reached over loopback.
func argvSecretRecipientsLocal(ctx context.Context) bool {
	declaration, _ := ctx.Value(secretUseContextKey{}).(*secretUseDeclaration)
	return declaration == nil || declaration.loopback
}

func secretUseConnectPorts(ctx context.Context) []uint16 {
	declaration, _ := ctx.Value(secretUseContextKey{}).(*secretUseDeclaration)
	if declaration == nil {
		return nil
	}
	return declaration.connectPorts
}
