package inputs

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// pendingCoordinatorAskFromVars rebuilds a pending ask card.
func pendingCoordinatorAskFromVars(vars map[string]any) (string, *workflowdef.UserFeedbackPrompt, bool) {
	if ask, ok := runstate.CoordinatorAskPendingFromVars(vars); ok {
		return ask.ID, &workflowdef.UserFeedbackPrompt{
			Prompt: ask.Prompt, ResponseType: ask.ResponseType, Options: append([]string(nil), ask.Options...),
			AllowOther: ask.AllowOther, ArtifactID: ask.ArtifactID, ArtifactIDs: append([]string(nil), ask.ArtifactIDs...), Purpose: ask.Purpose,
			Secret: ask.Secret,
		}, true
	}
	return "", nil, false
}

func normalizeAskUserRequest(req UserInputRequest) (normalizedAskUser, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return normalizedAskUser{}, askUserReject(policycode.AskUserPromptRequired, nil)
	}
	if n := utf8.RuneCountInString(prompt); n > MaxAskUserPromptRunes {
		return normalizedAskUser{}, askUserReject(policycode.AskUserPromptTooLong, map[string]any{
			"max_runes":        MaxAskUserPromptRunes,
			"ask_prompt_runes": n, "ask_prompt_limit": MaxAskUserPromptRunes,
			"runes": n,
		})
	}

	refs := runstate.CleanAskOptions(req.Artifacts)
	n := len(refs)
	if n > askUserCompareMax {
		return normalizedAskUser{}, askUserReject(policycode.AskUserCompareArity, map[string]any{"count": n, "ask_artifact_count": n, "ask_artifact_limit": askUserCompareMax, "reason": askArtifactReason(n)})
	}

	rawRT := req.ResponseType
	if rawRT != "" && !slices.Contains(api.AllFeedbackResponseTypeValues(), rawRT) {
		return normalizedAskUser{}, askUserReject(policycode.AskUserResponseTypeInvalid, map[string]any{"response_type": string(rawRT)})
	}
	if rawRT == api.FeedbackResponseSecret && n > 0 {
		return normalizedAskUser{}, askUserReject(policycode.AskUserSecretArtifactsForbidden, map[string]any{"count": n})
	}
	if rawRT != api.FeedbackResponseSecret && req.Secret != nil {
		return normalizedAskUser{}, askUserReject(policycode.AskUserSecretMetadataForbidden, map[string]any{"response_type": string(rawRT)})
	}
	reqPurpose := runstate.AskPurpose(strings.ToLower(strings.TrimSpace(req.Purpose)))
	if err := validateAskPurpose(req.Purpose, reqPurpose, n); err != nil {
		return normalizedAskUser{}, err
	}

	options := runstate.CleanAskOptions(req.Options)
	purpose := string(runstate.AskPurposeClarify)
	var rt api.FeedbackResponseType

	switch n {
	case 0:
		rt = workflowdef.ResolveFeedbackResponseType(rawRT)
		if reqPurpose == runstate.AskPurposeCompare {
			return normalizedAskUser{}, askUserReject(policycode.AskUserCompareArity, map[string]any{"count": 0, "ask_artifact_count": 0, "ask_artifact_limit": askUserCompareMax, "reason": askArtifactReason(0)})
		}
		if rt == api.FeedbackResponseSecret {
			if len(options) > 0 {
				return normalizedAskUser{}, askUserReject(policycode.AskUserOptionsForbidden, map[string]any{"response_type": string(rt)})
			}
			if req.Secret == nil || strings.TrimSpace(req.Secret.Name) == "" {
				return normalizedAskUser{}, askUserReject(policycode.AskUserSecretMetadataRequired, map[string]any{"field": "secret.name"})
			}
			secret := *req.Secret
			secret.Name = strings.TrimSpace(secret.Name)
			secret.Variable = strings.TrimSpace(secret.Variable)
			secret.Purpose = strings.TrimSpace(secret.Purpose)
			secret.Scope = strings.TrimSpace(secret.Scope)
			if secret.Scope == "" {
				secret.Scope = string(api.ManagedSecretScopeChat)
			}
			if secret.Variable != "" {
				if reason, holder, ok := secretmatch.ValidateSecretVariable(secret.Variable); !ok {
					data := map[string]any{"field": "secret.variable", "reason": reason}
					if holder != "" {
						data["secret_variable_holder"] = holder
					}
					return normalizedAskUser{}, askUserReject(policycode.SecretVariableInvalid, data)
				}
			}
			if field := invalidSecretMetadataField(secret); field != "" {
				return normalizedAskUser{}, askUserReject(policycode.AskUserSecretMetadataInvalid, map[string]any{"field": field})
			}
			if secret.Scope == string(api.ManagedSecretScopeProject) && secret.Purpose == "" {
				return normalizedAskUser{}, askUserReject(policycode.AskUserSecretMetadataRequired, map[string]any{
					"field": "secret.purpose",
				})
			}
			req.Secret = &secret
			purpose = "secret"
		} else if rt.IsChoice() {
			if len(options) < 2 {
				return normalizedAskUser{}, askUserReject(policycode.AskUserOptionsRequired, map[string]any{"ask_option_count": len(options), "ask_option_limit": 2})
			}
			if len(options) > MaxAskUserOptions {
				return normalizedAskUser{}, askUserReject(policycode.AskUserOptionsTooMany, map[string]any{
					"max_options":      MaxAskUserOptions,
					"ask_option_count": len(options), "ask_option_limit": MaxAskUserOptions,
					"count": len(options),
				})
			}
		} else if len(options) > 0 {
			return normalizedAskUser{}, askUserReject(policycode.AskUserOptionsForbidden, map[string]any{"response_type": string(rt)})
		}
	default:
		// Artifacts default to review; compare is an explicit purpose.
		if reqPurpose == runstate.AskPurposeCompare {
			if n < askUserCompareMin {
				return normalizedAskUser{}, askUserReject(policycode.AskUserCompareArity, map[string]any{"count": n, "ask_artifact_count": n, "ask_artifact_limit": askUserCompareMax, "reason": askArtifactReason(n)})
			}
			purpose = string(runstate.AskPurposeCompare)
			if len(options) > 0 {
				return normalizedAskUser{}, askUserReject(policycode.AskUserCompareOptions, map[string]any{
					"detail": "host synthesizes compare options",
					"count":  n,
				})
			}
			if rawRT != "" && rawRT != api.FeedbackResponseSingleChoice {
				return normalizedAskUser{}, askUserReject(policycode.AskUserCompareOptions, map[string]any{
					"detail": "compare requires single_choice",
					"count":  n,
				})
			}
			rt = api.FeedbackResponseSingleChoice
			options = synthesizeCompareOptions(n)
		} else {
			purpose = string(runstate.AskPurposeReview)
			if rawRT != "" && !rawRT.IsArtifactCompatible() {
				return normalizedAskUser{}, askUserReject(policycode.AskUserReviewOptions, map[string]any{
					"detail": "review does not support " + string(rawRT),
					"count":  n,
				})
			}
			if rawRT == api.FeedbackResponseText {
				if len(options) > 0 {
					return normalizedAskUser{}, askUserReject(policycode.AskUserOptionsForbidden, map[string]any{"response_type": string(rawRT)})
				}
				rt = api.FeedbackResponseText
				options = nil
			} else {
				rt = api.FeedbackResponseSingleChoice
				if len(options) > 0 {
					return normalizedAskUser{}, askUserReject(policycode.AskUserReviewOptions, map[string]any{
						"detail": "host synthesizes review options",
						"count":  n,
					})
				}
				options = append([]string(nil), askUserReviewOptions...)
			}
		}
	}

	return normalizedAskUser{
		prompt:       prompt,
		purpose:      purpose,
		rt:           rt,
		options:      options,
		artifactRefs: refs,
		secret:       req.Secret,
	}, nil
}

// askPurposes are the purposes as the refusal names them.
func askPurposes() []string {
	var out []string
	for _, purpose := range runstate.AllAskPurposeValues() {
		out = append(out, string(purpose))
	}
	return out
}

// validateAskPurpose checks that an explicit purpose names a mode and fits the
// artifact count: clarify carries none, review and compare carry some.
func validateAskPurpose(raw string, purpose runstate.AskPurpose, artifacts int) error {
	fits := true
	switch purpose {
	case "":
	case runstate.AskPurposeClarify:
		fits = artifacts == 0
	case runstate.AskPurposeReview:
		fits = artifacts > 0
	case runstate.AskPurposeCompare:
		// Arity is reported by ASK_USER_COMPARE_ARITY.
	default:
		fits = false
	}
	if fits {
		return nil
	}
	return askUserReject(policycode.AskUserPurposeInvalid, map[string]any{
		"purpose":            raw,
		"ask_purpose":        strings.TrimSpace(raw),
		"ask_purposes":       askPurposes(),
		"ask_artifact_count": artifacts,
		"reason":             askArtifactReason(artifacts),
	})
}

// askArtifactReason classifies the attached artifact count for refusal copy.
func askArtifactReason(n int) string {
	switch {
	case n == 0:
		return "no_artifacts"
	case n == 1:
		return "one_artifact"
	case n > askUserCompareMax:
		return "too_many_artifacts"
	default:
		return "several_artifacts"
	}
}
func pendingAskRejectData(vars map[string]any) map[string]any {
	if ask, ok := runstate.CoordinatorAskPendingFromVars(vars); ok {
		return map[string]any{"phase_id": ask.ID, "pending_input_id": ask.ID, "prompt": ask.Prompt}
	}
	phaseID, ok := runstate.PendingFeedbackPhase(vars)
	if !ok {
		phaseID = firstPendingDecisionPhase(vars)
	}
	phaseID = strings.TrimSpace(phaseID)
	if phaseID == "" {
		return nil
	}
	data := map[string]any{"phase_id": phaseID, "pending_input_id": phaseID}
	return data
}
func firstPendingDecisionPhase(vars map[string]any) string {
	bucket, _ := vars["user_decision"].(map[string]any)
	if bucket == nil {
		return ""
	}
	for phaseID, raw := range bucket {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if pending, _ := entry["pending"].(bool); pending {
			return strings.TrimSpace(phaseID)
		}
	}
	return ""
}
func synthesizeCompareOptions(n int) []string {
	if n < askUserCompareMin {
		n = askUserCompareMin
	}
	if n > askUserCompareMax {
		n = askUserCompareMax
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, askUserCompareLabels[i])
	}
	return out
}

// invalidSecretMetadataField names the field only; a value never enters a refusal.
func invalidSecretMetadataField(secret workflowdef.SecretInputSpec) string {
	switch {
	case utf8.RuneCountInString(secret.Name) > 80:
		return "secret.name"
	case utf8.RuneCountInString(secret.Purpose) > 240:
		return "secret.purpose"
	case !slices.Contains(api.AllManagedSecretScopeValues(), api.ManagedSecretScope(secret.Scope)):
		return "secret.scope"
	case secret.AgentUseTTLSeconds < 0 || secret.AgentUseTTLSeconds > maxAskSecretAgentUseLifetimeSeconds:
		return "secret.agent_use_ttl_seconds"
	default:
		return ""
	}
}

type normalizedAskUser struct {
	prompt       string
	purpose      string
	rt           api.FeedbackResponseType
	options      []string
	artifactID   string
	artifactIDs  []string
	artifactRefs []string
	secret       *workflowdef.SecretInputSpec
}

// attach records resolved artifact ids: one is a single review subject, two
// or more are the card's artifact set.
func (n *normalizedAskUser) attach(ids []string) {
	switch {
	case len(ids) == 1:
		n.artifactID, n.artifactIDs = ids[0], nil
	case len(ids) >= askUserCompareMin:
		n.artifactID, n.artifactIDs = "", append([]string(nil), ids...)
	}
}
