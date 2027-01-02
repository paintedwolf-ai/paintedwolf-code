package browser

import (
	"encoding/json"
	"errors"

	"github.com/go-rod/rod"
	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
)

// completedAction is a step that was carried out, as a later failure reports it.
type completedAction struct {
	Index             int    `json:"index"`
	Type              string `json:"type"`
	Locators          string `json:"locators,omitempty"`
	LocatorsTruncated bool   `json:"locators_truncated,omitempty"`
	// DocumentReplaced says the page moved to another document after the step.
	DocumentReplaced bool `json:"document_replaced,omitempty"`
}

func completedActions(actions []CaptureAction, results []json.RawMessage) []completedAction {
	completed := make([]completedAction, 0, len(results))
	for i, res := range results {
		var done struct {
			Effect struct {
				DocumentReplaced bool `json:"document_replaced"`
			} `json:"effect"`
		}
		_ = json.Unmarshal(res, &done)
		locators, clipped := truncateUTF8Bytes(locatorSummary(actions[i]), 256)
		completed = append(completed, completedAction{
			Index: i, Type: actions[i].Type, Locators: locators, LocatorsTruncated: clipped,
			DocumentReplaced: done.Effect.DocumentReplaced,
		})
	}
	return completed
}

// withCompleted names the steps a drive had carried out when something after them failed,
// so the failure does not read as a drive that never ran.
func withCompleted(err error, actions []CaptureAction, results []json.RawMessage) error {
	if err == nil || len(results) == 0 {
		return err
	}
	rej, err := asReject("after_actions", err)
	if _, named := rej.Data["completed_actions"]; !named {
		rej.Data["completed_actions"] = completedActions(actions, results)
		rej.Data["completed_action_count"] = len(results)
	}
	return err
}

func (h *HeldPage) runCaptureActions(page *rod.Page, actions []CaptureAction, idle bool, afterAction func(CaptureAction, json.RawMessage) error) ([]json.RawMessage, error) {
	settling := newSettleBudget()
	results, err := runActionBatch(actions, func(act CaptureAction) (json.RawMessage, error) {
		if idle && act.Wait == "" {
			act.Wait = DefaultWaitIdle
		}
		return h.runAction(page, act, settling)
	}, afterAction)
	return results, h.withPendingNavigation(err)
}

// withPendingNavigation says of a failure that the page was still loading its next document.
// The browser answers no question about the page until that request ends.
func (h *HeldPage) withPendingNavigation(err error) error {
	if err == nil || h.Evidence.pendingNavigation() == nil {
		return err
	}
	rej, err := asReject("navigation_pending", err)
	rej.Data["navigation_pending"] = true
	return err
}

// asReject finds the rejection in err, or adds one for a page the browser could not read,
// keeping the cause.
func asReject(reason string, err error) (*browserengine.RejectError, error) {
	rej := &browserengine.RejectError{}
	if !errors.As(err, &rej) {
		err = errors.Join(cdpUnavailable(reason, err), err)
		_ = errors.As(err, &rej)
	}
	if rej.Data == nil {
		rej.Data = map[string]any{}
	}
	return rej, err
}

// A rejected batch names its completed prefix.
func runActionBatch(actions []CaptureAction, run func(CaptureAction) (json.RawMessage, error), afterAction func(CaptureAction, json.RawMessage) error) ([]json.RawMessage, error) {
	if err := validateActions(actions); err != nil {
		return nil, err
	}
	results := make([]json.RawMessage, 0, len(actions))
	for i, act := range actions {
		act.TimeoutMS = stepTimeoutMS(act.kind())
		res, err := run(act)
		if err != nil || !driverOK(res) {
			data := actionFailedData(i, act, res, err)
			data["completed_actions"] = completedActions(actions, results)
			return results, browserengine.Reject(policycode.CaptureActionFailed, data)
		}
		results = append(results, res)
		if afterAction != nil {
			if err := afterAction(act, res); err != nil {
				return results, withCompleted(err, actions, results)
			}
		}
	}
	return results, nil
}
