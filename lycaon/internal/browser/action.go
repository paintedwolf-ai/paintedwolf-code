package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	MaxCaptureActions = 20
	DefaultWaitIdle   = "idle"
	NavTimeout        = 30 * time.Second
	// ActionTimeout bounds one driver call; it outlasts the longest step
	// deadline, so the step's own deadline decides when it gives up.
	ActionTimeout = 45 * time.Second
	// targetTimeoutMS bounds a step finding and reaching its target.
	targetTimeoutMS = 10000
	// waitForTimeoutMS bounds a wait_for step.
	waitForTimeoutMS = 30000
	// MaxTypedRunes bounds one type or fill value.
	MaxTypedRunes = 4096
	// MaxHoldMS bounds a hover dwell or drag hold.
	MaxHoldMS = 5000
)

// ActionLocator names an element the way a reader finds it. Precedence: testid,
// selector, role with label or text, label, then text.
type ActionLocator struct {
	Testid   string `json:"testid,omitempty"`
	Selector string `json:"selector,omitempty"`
	Role     string `json:"role,omitempty"`
	Label    string `json:"label,omitempty"`
	Text     string `json:"text,omitempty"`
}

func (l ActionLocator) empty() bool {
	return strings.TrimSpace(l.Testid+l.Selector+l.Role+l.Label+l.Text) == ""
}

func (l ActionLocator) driverArgs() map[string]any {
	return map[string]any{"testid": l.Testid, "selector": l.Selector, "role": l.Role, "label": l.Label, "text": l.Text}
}

// ActionOffset is a distance in CSS pixels.
type ActionOffset struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// ActionClick is the click drive step's type.
const ActionClick = "click"

// CaptureAction is one bounded drive step. Pointer and keyboard steps reach the
// page as trusted browser input at the point the target actually receives.
type CaptureAction struct {
	Type string `json:"type"`
	ActionLocator
	Value     string         `json:"value,omitempty"`
	Key       string         `json:"key,omitempty"`
	Modifiers []string       `json:"modifiers,omitempty"`
	Button    string         `json:"button,omitempty"`
	Count     int            `json:"count,omitempty"`
	To        *ActionLocator `json:"to,omitempty"`
	By        *ActionOffset  `json:"by,omitempty"`
	HoldMS    int            `json:"hold_ms,omitempty"`
	Routes    []RouteRule    `json:"routes,omitempty"`
	Gone      bool           `json:"gone,omitempty"`
	// TimeoutMS is the deadline the host gives the step's driver call.
	TimeoutMS int    `json:"-"`
	Wait      string `json:"wait,omitempty"`
}

func (a CaptureAction) kind() string {
	return strings.ToLower(strings.TrimSpace(a.Type))
}

func (h *HeldPage) runAction(page *rod.Page, act CaptureAction) (json.RawMessage, error) {
	defer h.syncLiveURL(page)
	var effect *actionEffect
	if stepKinds[act.kind()].sendsInput {
		begun := beginActionEffect(page)
		effect = &begun
	}
	res, err := dispatchAction(page, h.drive, act)
	if err != nil || !driverOK(res) {
		return res, err
	}
	return observeAction(page, act, effect, res)
}

// observeAction adds to a finished step's result what the page became after it. With a wait
// for idle, the state and the effect are those of one document: the one the page settled on.
func observeAction(page *rod.Page, act CaptureAction, effect *actionEffect, res json.RawMessage) (json.RawMessage, error) {
	var out json.RawMessage
	observe := func() error {
		settled, err := settleAction(page, act, res)
		if err == nil && effect != nil {
			settled, err = effect.attach(page, settled)
		}
		out = settled
		return err
	}
	if strings.TrimSpace(act.Wait) != DefaultWaitIdle {
		err := observe()
		return out, err
	}
	if err := onOneDocument(page, observe); err != nil && out == nil {
		// The page could not be read at all; the step is done and its result says so.
		err = observe()
		return out, err
	}
	return out, nil
}

func dispatchAction(page *rod.Page, drive *pageDrive, act CaptureAction) (json.RawMessage, error) {
	switch act.kind() {
	case ActionClick:
		return clickAction(page, drive, act)
	case "hover":
		return hoverAction(page, drive, act)
	case "drag":
		return dragAction(page, drive, act)
	case "scroll":
		return scrollAction(page, drive, act)
	case "fill":
		return fillAction(page, drive, act)
	case "type":
		return typeAction(page, drive, act)
	case "select":
		return selectAction(page, act)
	case "press":
		return pressAction(page, act)
	case "route":
		return routeAction(drive, act)
	case "wait_for":
		return driverCall(page, "waitFor", withTimeout(act.waitForArgs(), act.TimeoutMS))
	case "wait":
		return waitAction(page, act)
	default:
		return nil, fmt.Errorf("unknown action type %q", act.Type)
	}
}

func selectAction(page *rod.Page, act CaptureAction) (json.RawMessage, error) {
	opts := withTimeout(act.driverArgs(), act.TimeoutMS)
	opts["value"] = act.Value
	var report json.RawMessage
	document, found, err := findOnOneDocument(page, opts, func() (bool, error) {
		var err error
		report, err = driverCall(page, "awaitSelect", opts)
		return err == nil && driverOK(report), err
	})
	if err != nil || !found {
		return report, err
	}
	return driverAct(page, document, "select", opts)
}

func (act CaptureAction) waitForArgs() map[string]any {
	return map[string]any{"selector": act.Selector, "text": act.Text, "gone": act.Gone}
}

func withTimeout(opts map[string]any, timeoutMS int) map[string]any {
	if timeoutMS > 0 {
		opts["timeout_ms"] = timeoutMS
	}
	return opts
}

func waitAction(page *rod.Page, act CaptureAction) (json.RawMessage, error) {
	wait := strings.TrimSpace(act.Wait)
	if wait == "" || wait == DefaultWaitIdle {
		return driverCall(page, "waitIdle", map[string]any{})
	}
	return nil, fmt.Errorf("wait action requires wait=idle")
}

func pause(page *rod.Page, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-page.GetContext().Done():
		return page.GetContext().Err()
	case <-timer.C:
		return nil
	}
}

// settleAction waits for the page to be idle after a step that is already done. A page that
// does not become idle is part of the step's result; it does not undo the step.
func settleAction(page *rod.Page, act CaptureAction, res json.RawMessage) (json.RawMessage, error) {
	if !driverOK(res) || act.kind() == "wait" || strings.TrimSpace(act.Wait) != DefaultWaitIdle {
		return res, nil
	}
	var result map[string]json.RawMessage
	if err := json.Unmarshal(res, &result); err != nil {
		return res, err
	}
	var settled struct {
		State json.RawMessage `json:"state"`
		Error string          `json:"error"`
	}
	idleRes, err := driverCall(page, "waitIdle", map[string]any{})
	if err == nil {
		err = json.Unmarshal(idleRes, &settled)
	}
	if err == nil && !driverOK(idleRes) {
		err = errors.New(settled.Error)
	}
	if len(settled.State) > 0 {
		result["state"] = settled.State
	}
	if err != nil {
		unsettled, _ := literaljson.Marshal(map[string]any{"reached": false, "reason": err.Error()})
		result["idle"] = unsettled
	}
	return literaljson.Marshal(result)
}
