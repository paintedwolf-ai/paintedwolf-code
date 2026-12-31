package loopwake

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watchkind"
)

func parseWaitRequest(args map[string]any) (waitRequest, error) {
	subscription, err := resolveConditions(args["conditions"])
	if err != nil {
		return waitRequest{}, err
	}
	request := waitRequest{
		Resume:           parseWaitResumeArg(args["resume"]),
		TimeoutMS:        DefaultWaitSeconds * 1000,
		waitSubscription: subscription,
	}
	if raw, present := args["until_complete"]; present {
		value, ok := raw.(bool)
		if !ok {
			return waitRequest{}, fmt.Errorf("until_complete must be a boolean")
		}
		request.UntilComplete = value
		request.ExplicitMode = true
		if value {
			request.TimeoutMS = MaxWaitSeconds * 1000
		}
	}
	if value, ok := args["timeout_ms"]; ok {
		switch n := value.(type) {
		case float64:
			request.TimeoutMS = int(n)
		case int:
			request.TimeoutMS = n
		case int64:
			request.TimeoutMS = int(n)
		}
		request.ExplicitMode = true
	}
	if request.TimeoutMS > MaxWaitSeconds*1000 {
		request.TimeoutMS = MaxWaitSeconds * 1000
	}
	request.Reason, _ = args["reason"].(string)
	request.Reason = strings.TrimSpace(request.Reason)
	if request.Reason == "" {
		request.Reason = "Waiting"
	}
	return request, nil
}

func resolveConditions(raw any) (waitSubscription, error) {
	if raw == nil {
		return waitSubscription{Triggers: []WaitTrigger{WaitTriggerTimer}}, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return waitSubscription{}, fmt.Errorf("conditions must be an array")
	}
	if len(items) == 0 {
		return waitSubscription{Triggers: []WaitTrigger{WaitTriggerTimer}, ExplicitConditions: true}, nil
	}
	conditions := make([]awaitstore.Condition, 0, len(items))
	triggers := make([]WaitTrigger, 0, len(items)+1)
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			return waitSubscription{}, fmt.Errorf("each wait condition must be an object")
		}
		kind, _ := obj["kind"].(string)
		trimmedKind := strings.TrimSpace(kind)
		trigger := WaitTrigger(trimmedKind)
		if _, allowed := validWaitTriggers[trigger]; !allowed || trigger == WaitTriggerTimer {
			return waitSubscription{}, fmt.Errorf("unsupported wait condition %q", kind)
		}
		if err := validateConditionShape(trigger, obj); err != nil {
			return waitSubscription{}, err
		}
		condition := awaitstore.Condition{Kind: trimmedKind}
		if rawHandles, present := obj["handles"]; present {
			parsed, err := ResolveProcessHandlesArgs(rawHandles)
			if err != nil {
				return waitSubscription{}, err
			}
			condition.Handles = parsed
		}
		if trigger == WaitTriggerWatchMatch && (len(condition.Handles) == 0 || len(condition.Handles) > watch.MaxWaitHandles) {
			return waitSubscription{}, fmt.Errorf("watch_match requires 1 to %d handles", watch.MaxWaitHandles)
		}
		switch trigger {
		case WaitTriggerHTTPReady:
			parsed, err := ParseHTTPReadyCondition(obj)
			if err != nil {
				return waitSubscription{}, err
			}
			condition = parsed
		case WaitTriggerPortReady:
			parsed, err := ParsePortReadyCondition(obj)
			if err != nil {
				return waitSubscription{}, err
			}
			condition = parsed
		case WaitTriggerTimer, WaitTriggerNextWorkerDone, WaitTriggerAllWorkersIdle, WaitTriggerOverlayPromote,
			WaitTriggerScanDone, WaitTriggerProcessDone, WaitTriggerWatchMatch, WaitTriggerProgramDone:
		}
		conditions = append(conditions, condition)
		if trigger != WaitTriggerWatchMatch {
			triggers = append(triggers, trigger)
		}
	}
	return waitSubscription{
		Conditions: conditions, Triggers: ensureTimerBackstop(triggers),
		ProcessHandles:     conditionTargets(conditions, WaitTriggerProcessDone).filter(),
		WorkerHandles:      conditionTargets(conditions, WaitTriggerNextWorkerDone).filter(),
		WatchHandles:       watchHandlesFromConditions(conditions),
		ExplicitConditions: true,
	}, nil
}

func validateConditionShape(trigger WaitTrigger, obj map[string]any) error {
	for field := range obj {
		if field != "kind" && !watchkind.Accepts(string(trigger), field) {
			return fmt.Errorf("%s does not accept %s", trigger, field)
		}
	}
	return nil
}

// ParseHTTPReadyCondition validates and normalizes an http_ready condition.
func ParseHTTPReadyCondition(obj map[string]any) (awaitstore.Condition, error) {
	rawURL, _ := obj["url"].(string)
	declared, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return awaitstore.Condition{}, fmt.Errorf("http_ready: invalid url: %w", err)
	}
	if declared.Fragment != "" {
		return awaitstore.Condition{}, fmt.Errorf("http_ready url cannot contain a fragment")
	}
	if declared.Port() != "" || strings.HasSuffix(declared.Host, ":") {
		if _, err := parseHTTPWaitPort(declared); err != nil {
			return awaitstore.Condition{}, err
		}
	}
	if portRaw, ok := obj["port"]; ok {
		portVal, valid := awaitstore.ConditionInteger(portRaw)
		if !valid || portVal <= 0 || portVal > 65535 {
			return awaitstore.Condition{}, fmt.Errorf("http_ready port must be within 1..65535")
		}
		if declaredPort := declared.Port(); declaredPort != "" {
			if declaredPort != strconv.FormatInt(portVal, 10) {
				return awaitstore.Condition{}, fmt.Errorf("http_ready port %d conflicts with url port %s", portVal, declaredPort)
			}
		} else {
			declared.Host = net.JoinHostPort(declared.Hostname(), strconv.FormatInt(portVal, 10))
			rawURL = declared.String()
		}
	}
	target, _, err := parseHTTPWaitTarget(rawURL)
	if err != nil {
		return awaitstore.Condition{}, err
	}
	method, _ := obj["method"].(string)
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = "GET"
	}
	if method != "GET" && method != "HEAD" {
		return awaitstore.Condition{}, fmt.Errorf("http_ready method must be GET or HEAD")
	}
	minimum := statusBound(obj, "status_min", 200)
	maximum := statusBound(obj, "status_max", 399)
	if minimum < 100 || maximum > 599 || minimum > maximum {
		return awaitstore.Condition{}, fmt.Errorf("http_ready status range must be within 100..599")
	}
	return awaitstore.Condition{Kind: string(WaitTriggerHTTPReady), URL: target.String(), Method: method, StatusMin: minimum, StatusMax: maximum}, nil
}

// ParsePortReadyCondition validates and normalizes a port_ready condition.
func ParsePortReadyCondition(obj map[string]any) (awaitstore.Condition, error) {
	host, _ := obj["host"].(string)
	host = strings.TrimSpace(host)
	if host == "" {
		host = "localhost"
	}
	if ip := net.ParseIP(host); ip == nil && strings.ContainsAny(host, "\x00\r\n\t:/") {
		return awaitstore.Condition{}, fmt.Errorf("port_ready host must be a hostname or IP without a port")
	}
	port, valid := awaitstore.ConditionInteger(obj["port"])
	if !valid || port < 1 || port > 65535 {
		return awaitstore.Condition{}, fmt.Errorf("port_ready requires a port from 1 to 65535")
	}
	return awaitstore.Condition{Kind: string(WaitTriggerPortReady), Host: host, Port: uint16(port)}, nil
}

func statusBound(obj map[string]any, field string, fallback int) int {
	raw, present := obj[field]
	if !present {
		return fallback
	}
	n, valid := awaitstore.ConditionInteger(raw)
	if !valid || n < 100 || n > 599 {
		return 0
	}
	return int(n)
}

func conditionsFromTriggers(triggers []WaitTrigger, processHandles, workerHandles []string) []awaitstore.Condition {
	out := make([]awaitstore.Condition, 0, len(triggers))
	for _, trigger := range triggers {
		if trigger == WaitTriggerTimer {
			continue
		}
		condition := awaitstore.Condition{Kind: string(trigger)}
		switch trigger {
		case WaitTriggerProcessDone:
			condition.Handles = append([]string(nil), processHandles...)
		case WaitTriggerNextWorkerDone:
			condition.Handles = append([]string(nil), workerHandles...)
		case WaitTriggerTimer, WaitTriggerAllWorkersIdle, WaitTriggerOverlayPromote, WaitTriggerScanDone,
			WaitTriggerWatchMatch, WaitTriggerHTTPReady, WaitTriggerPortReady, WaitTriggerProgramDone:
		}
		out = append(out, condition)
	}
	return out
}

func triggersFromConditions(conditions []awaitstore.Condition) ([]WaitTrigger, []string) {
	triggers := make([]WaitTrigger, 0, len(conditions)+1)
	for _, condition := range conditions {
		if condition.Kind == watch.ConditionWatchMatch {
			continue
		}
		triggers = append(triggers, WaitTrigger(condition.Kind))
	}
	return ensureTimerBackstop(triggers), conditionTargets(conditions, WaitTriggerProcessDone).filter()
}

// An unfiltered alternative accepts every event. Keep the named alternatives
// for validation and the direct check of commands that have already finished.
type waitTargets struct {
	named []string
	any   bool
}

func conditionTargets(conditions []awaitstore.Condition, trigger WaitTrigger) waitTargets {
	var targets waitTargets
	for _, condition := range conditions {
		if condition.Kind != string(trigger) {
			continue
		}
		if len(condition.Handles) == 0 {
			targets.any = true
		}
		targets.named = append(targets.named, condition.Handles...)
	}
	targets.named = normalizeProcessHandles(targets.named)
	return targets
}

func (targets waitTargets) filter() []string {
	if targets.any {
		return nil
	}
	return targets.named
}

func cloneConditions(conditions []awaitstore.Condition) []awaitstore.Condition {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]awaitstore.Condition, len(conditions))
	for i, c := range conditions {
		c.Handles = append([]string(nil), c.Handles...)
		out[i] = c
	}
	return out
}

func hasUnscopedProcessCondition(conditions []awaitstore.Condition) bool {
	for _, c := range conditions {
		if c.Kind == string(WaitTriggerProcessDone) && len(c.Handles) == 0 {
			return true
		}
	}
	return false
}
