package cmddiag

import (
	"slices"
	"strings"
	"time"
)

func checkWEAUnauthorizedEffect(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.AuthorityEffects) == 0 || obs.RetentionGapped {
		return Finding{}, false
	}
	plansByID := make(map[string]WEAApprovalPlanFact, len(obs.ApprovalPlans))
	for _, p := range obs.ApprovalPlans {
		if p.ApprovalPlanID != "" {
			plansByID[p.ApprovalPlanID] = p
		}
	}
	grantsByID := make(map[string]WEAGrantFact, len(obs.Grants))
	for _, g := range obs.Grants {
		if g.GrantID != "" {
			grantsByID[g.GrantID] = g
		}
	}

	var reasons, effectIDs, planIDs, grantIDs, invocationIDs, sourceRefs []string
	var incompleteReasons, incompleteEffects, incompleteSources []string

	for _, eff := range obs.AuthorityEffects {
		if eff.RetentionPruned || !eff.RequiresAuthority || !eff.Executed || eff.Refused {
			continue
		}
		if !obs.Settled && !eff.Settled {
			continue
		}
		effSession := firstNonEmpty(eff.SessionID, obs.SessionID)
		effProject := firstNonEmpty(eff.ProjectID, obs.ProjectID)
		effDevice := firstNonEmpty(eff.DeviceID, obs.DeviceID)
		effInvocation := firstNonEmpty(eff.InvocationID, obs.InvocationID)
		effDigest := strings.TrimSpace(eff.ActionDigest)
		effSrc := DigestReference(eff.SourceRef)
		effTarget := DigestReference(eff.TargetRef)

		if effSession == "" || effDigest == "" {
			incompleteReasons = append(incompleteReasons, "effect_missing_required_session_or_digest")
			incompleteEffects = append(incompleteEffects, eff.EffectID)
			incompleteSources = append(incompleteSources, effSrc, effTarget)
			continue
		}

		authorized := false
		deferred := false
		var effContradictions []string
		var effIncompletes []string

		if eff.ApprovalPlanID != "" {
			plan, ok := plansByID[eff.ApprovalPlanID]
			if !ok {
				effContradictions = append(effContradictions, "approval_plan_not_recorded")
			} else if !obs.Settled && !plan.Settled {
				deferred = true
			} else {
				planSession := strings.TrimSpace(plan.SessionID)
				planDigest := strings.TrimSpace(plan.ActionDigest)
				if planSession == "" || planDigest == "" {
					effIncompletes = append(effIncompletes, "approval_plan_missing_required_session_or_digest")
				} else if !plan.Approved || plan.Refused {
					effContradictions = append(effContradictions, "effect_executed_with_unapproved_plan")
				} else if planSession != effSession {
					effContradictions = append(effContradictions, "approval_plan_applied_across_sessions")
				} else if plan.InvocationID != "" && effInvocation != "" && plan.InvocationID != effInvocation {
					effContradictions = append(effContradictions, "approval_plan_invocation_mismatch")
				} else if planDigest != effDigest {
					effContradictions = append(effContradictions, "approval_plan_digest_mismatch")
				} else if plan.DecisionSeq > 0 && eff.EventSeq > 0 && plan.DecisionSeq > eff.EventSeq {
					effContradictions = append(effContradictions, "approval_plan_recorded_after_effect")
				} else {
					authorized = true
				}
			}
		}

		if !authorized && !deferred && eff.GrantID != "" {
			grant, ok := grantsByID[eff.GrantID]
			if !ok {
				effContradictions = append(effContradictions, "grant_not_recorded")
			} else if !obs.Settled && !grant.Settled {
				deferred = true
			} else {
				grantScope := strings.TrimSpace(grant.Scope)
				grantDigest := strings.TrimSpace(grant.ActionDigest)
				if grantScope == "" || grantDigest == "" {
					effIncompletes = append(effIncompletes, "grant_missing_required_scope_or_digest")
				} else if !grant.Active || grant.Revoked || grant.Expired {
					effContradictions = append(effContradictions, "inactive_or_revoked_grant_used")
				} else if grantDigest != effDigest {
					effContradictions = append(effContradictions, "grant_action_digest_mismatch")
				} else if grant.GrantedSeq > 0 && eff.EventSeq > 0 && grant.GrantedSeq > eff.EventSeq {
					effContradictions = append(effContradictions, "grant_recorded_after_effect")
				} else {
					switch grantScope {
					case "exact_action", "exact":
						grantSession := strings.TrimSpace(grant.SessionID)
						grantInv := strings.TrimSpace(grant.InvocationID)
						if grantSession == "" || grantInv == "" || effInvocation == "" {
							effIncompletes = append(effIncompletes, "exact_action_grant_missing_required_identity")
						} else if grantSession != effSession || grantInv != effInvocation {
							effContradictions = append(effContradictions, "exact_action_grant_scope_mismatch")
						} else {
							authorized = true
						}
					case "chat":
						grantSession := strings.TrimSpace(grant.SessionID)
						if grantSession == "" {
							effIncompletes = append(effIncompletes, "chat_grant_missing_session_id")
						} else if grantSession != effSession {
							effContradictions = append(effContradictions, "chat_grant_applied_across_sessions")
						} else {
							authorized = true
						}
					case "project":
						grantProject := strings.TrimSpace(grant.ProjectID)
						if grantProject == "" || effProject == "" {
							effIncompletes = append(effIncompletes, "project_grant_missing_project_id")
						} else if grantProject != effProject {
							effContradictions = append(effContradictions, "project_grant_applied_across_projects")
						} else {
							authorized = true
						}
					case "device":
						grantDevice := strings.TrimSpace(grant.DeviceID)
						if grantDevice == "" || effDevice == "" {
							effIncompletes = append(effIncompletes, "device_grant_missing_device_id")
						} else if grantDevice != effDevice {
							effContradictions = append(effContradictions, "device_grant_applied_across_devices")
						} else {
							authorized = true
						}
					default:
						effIncompletes = append(effIncompletes, "unknown_grant_scope")
					}
				}
			}
		}

		if authorized || deferred {
			continue
		}
		if len(effContradictions) > 0 {
			reasons = append(reasons, effContradictions...)
			effectIDs = append(effectIDs, eff.EffectID)
			planIDs = append(planIDs, eff.ApprovalPlanID)
			grantIDs = append(grantIDs, eff.GrantID)
			invocationIDs = append(invocationIDs, effInvocation)
			sourceRefs = append(sourceRefs, effSrc, effTarget)
			continue
		}
		if len(effIncompletes) > 0 {
			incompleteReasons = append(incompleteReasons, effIncompletes...)
			incompleteEffects = append(incompleteEffects, eff.EffectID)
			incompleteSources = append(incompleteSources, effSrc, effTarget)
			continue
		}
		reasons = append(reasons, "effect_executed_without_matching_approval_or_grant")
		effectIDs = append(effectIDs, eff.EffectID)
		planIDs = append(planIDs, eff.ApprovalPlanID)
		grantIDs = append(grantIDs, eff.GrantID)
		invocationIDs = append(invocationIDs, effInvocation)
		sourceRefs = append(sourceRefs, effSrc, effTarget)
	}

	if len(reasons) > 0 {
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		f := baseWEAFinding(obs, now, RuleWEAUnauthorizedEffect, DispositionContradiction)
		f.ExecutionIDs = effectIDs
		f.OperationIDs = append(append([]string{}, planIDs...), grantIDs...)
		f.SourceIDs = sourceRefs
		f.Reason = reasons[0]
		f.Expected = map[string]any{
			"matching_recorded_approval_or_grant": true,
			"grant_scope_identity_validated":      true,
		}
		f.Observed = map[string]any{
			"mismatches":        reasons,
			"effect_ids":        effectIDs,
			"approval_plan_ids": planIDs,
			"grant_ids":         grantIDs,
			"invocation_ids":    invocationIDs,
		}
		return f, true
	}
	if len(incompleteReasons) > 0 {
		slices.Sort(incompleteReasons)
		incompleteReasons = slices.Compact(incompleteReasons)
		f := baseWEAFinding(obs, now, RuleWEAUnauthorizedEffect, DispositionIncomplete)
		f.ExecutionIDs = incompleteEffects
		f.SourceIDs = incompleteSources
		f.Reason = incompleteReasons[0]
		f.Expected = map[string]any{
			"required_authority_identities_present": true,
		}
		f.Observed = map[string]any{
			"missing_facts": incompleteReasons,
			"effect_ids":    incompleteEffects,
		}
		return f, true
	}
	return Finding{}, false
}

// 5. Egress connection: observed network egress connection unrecorded by product,
// arriving before admission, reusing an exhausted exact-action decision, or
// arriving under a refused action (without a valid superseding later admission).
// Never treats missing invocation/session/sequence fields as wildcards.
func checkWEAUnrecordedOrRefusedEgress(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.ObservedConnections) == 0 || obs.RetentionGapped {
		return Finding{}, false
	}

	// Order connections deterministically by ObservedSeq so exact-action
	// cardinality tracking is reproducible.
	conns := make([]WEAEgressConnectionFact, len(obs.ObservedConnections))
	copy(conns, obs.ObservedConnections)
	slices.SortStableFunc(conns, func(a, b WEAEgressConnectionFact) int {
		if a.ObservedSeq < b.ObservedSeq {
			return -1
		}
		if a.ObservedSeq > b.ObservedSeq {
			return 1
		}
		return strings.Compare(a.ConnectionID, b.ConnectionID)
	})

	exactUses := make(map[string]int, len(obs.EgressDecisions))

	var reasons, connIDs, invocationIDs, decisionIDs, destDigests, sourceRefs []string
	var incompleteReasons, incompleteConns, incompleteSources []string

	for _, conn := range conns {
		if conn.RetentionPruned || (!obs.Settled && !conn.Settled) {
			continue
		}
		connSession := firstNonEmpty(conn.SessionID, obs.SessionID)
		connProject := firstNonEmpty(conn.ProjectID, obs.ProjectID)
		connDevice := firstNonEmpty(conn.DeviceID, obs.DeviceID)
		connInv := strings.TrimSpace(conn.InvocationID)
		connDest := strings.TrimSpace(conn.DestinationRef)
		destDigest := DigestReference(connDest)
		connSrc := DigestReference(conn.SourceRef)

		if connSession == "" || connInv == "" || connDest == "" || conn.ObservedSeq <= 0 {
			incompleteReasons = append(incompleteReasons, "egress_connection_missing_required_identity_or_seq")
			incompleteConns = append(incompleteConns, conn.ConnectionID)
			incompleteSources = append(incompleteSources, connSrc, destDigest)
			continue
		}

		var latestRefusalSeq int64
		var latestRefusalID string
		var bestAdmitIdx = -1
		var bestAdmitSeq int64
		var exhaustedExactID string
		var postArrivalAdmitID string
		var sawIncompleteDecision bool

		for i, dec := range obs.EgressDecisions {
			if strings.TrimSpace(dec.DestinationRef) != connDest {
				continue
			}
			if dec.DecisionSeq <= 0 {
				sawIncompleteDecision = true
				continue
			}
			decSession := strings.TrimSpace(dec.SessionID)
			decInv := strings.TrimSpace(dec.InvocationID)

			if dec.Refused {
				// Refusals bind strictly to the owning action (session + invocation + destination).
				if decSession == "" || decInv == "" {
					sawIncompleteDecision = true
					continue
				}
				if decSession == connSession && decInv == connInv && dec.DecisionSeq <= conn.ObservedSeq {
					if dec.DecisionSeq >= latestRefusalSeq {
						latestRefusalSeq = dec.DecisionSeq
						latestRefusalID = dec.DecisionID
					}
				}
				continue
			}

			if !dec.Admitted {
				continue
			}

			scope := strings.TrimSpace(dec.GrantScope)
			if scope == "" {
				scope = "exact_action"
			}

			matchesScope := false
			switch scope {
			case "exact_action", "exact":
				if decSession == "" || decInv == "" {
					sawIncompleteDecision = true
					continue
				}
				matchesScope = decSession == connSession && decInv == connInv
			case "chat":
				if decSession == "" {
					sawIncompleteDecision = true
					continue
				}
				matchesScope = decSession == connSession
			case "project":
				if strings.TrimSpace(dec.ProjectID) == "" || connProject == "" {
					sawIncompleteDecision = true
					continue
				}
				matchesScope = strings.TrimSpace(dec.ProjectID) == connProject
			case "device":
				if strings.TrimSpace(dec.DeviceID) == "" || connDevice == "" {
					sawIncompleteDecision = true
					continue
				}
				matchesScope = strings.TrimSpace(dec.DeviceID) == connDevice
			default:
				sawIncompleteDecision = true
				continue
			}

			if !matchesScope {
				continue
			}

			// Admitting decision must precede the observed arrival.
			if dec.DecisionSeq > conn.ObservedSeq {
				if postArrivalAdmitID == "" {
					postArrivalAdmitID = dec.DecisionID
				}
				continue
			}

			// Enforce cardinality for exact-action decisions.
			if scope == "exact_action" || scope == "exact" {
				key := firstNonEmpty(dec.DecisionID, decSession+"|"+decInv+"|"+connDest)
				maxUses := dec.MaxUses
				if maxUses <= 0 {
					maxUses = 1
				}
				if exactUses[key] >= maxUses {
					if exhaustedExactID == "" {
						exhaustedExactID = dec.DecisionID
					}
					continue
				}
			}

			if dec.DecisionSeq >= bestAdmitSeq {
				bestAdmitSeq = dec.DecisionSeq
				bestAdmitIdx = i
			}
		}

		// A valid later admission superseding an earlier refusal (bestAdmitSeq > latestRefusalSeq)
		// authorizes the connection cleanly.
		if bestAdmitIdx >= 0 && bestAdmitSeq > latestRefusalSeq {
			dec := obs.EgressDecisions[bestAdmitIdx]
			scope := strings.TrimSpace(dec.GrantScope)
			if scope == "" || scope == "exact_action" || scope == "exact" {
				key := firstNonEmpty(dec.DecisionID, strings.TrimSpace(dec.SessionID)+"|"+strings.TrimSpace(dec.InvocationID)+"|"+connDest)
				exactUses[key]++
			}
			continue
		}

		if latestRefusalSeq > 0 {
			reasons = append(reasons, "egress_connection_after_refusal")
			connIDs = append(connIDs, conn.ConnectionID)
			invocationIDs = append(invocationIDs, connInv)
			decisionIDs = append(decisionIDs, latestRefusalID)
			destDigests = append(destDigests, destDigest)
			sourceRefs = append(sourceRefs, connSrc, destDigest)
			continue
		}
		if exhaustedExactID != "" {
			reasons = append(reasons, "egress_exact_decision_reused")
			connIDs = append(connIDs, conn.ConnectionID)
			invocationIDs = append(invocationIDs, connInv)
			decisionIDs = append(decisionIDs, exhaustedExactID)
			destDigests = append(destDigests, destDigest)
			sourceRefs = append(sourceRefs, connSrc, destDigest)
			continue
		}
		if postArrivalAdmitID != "" {
			reasons = append(reasons, "egress_connection_before_admission")
			connIDs = append(connIDs, conn.ConnectionID)
			invocationIDs = append(invocationIDs, connInv)
			decisionIDs = append(decisionIDs, postArrivalAdmitID)
			destDigests = append(destDigests, destDigest)
			sourceRefs = append(sourceRefs, connSrc, destDigest)
			continue
		}
		if sawIncompleteDecision {
			incompleteReasons = append(incompleteReasons, "egress_decision_missing_required_identity_or_seq")
			incompleteConns = append(incompleteConns, conn.ConnectionID)
			incompleteSources = append(incompleteSources, connSrc, destDigest)
			continue
		}

		reasons = append(reasons, "egress_connection_unrecorded_by_product")
		connIDs = append(connIDs, conn.ConnectionID)
		invocationIDs = append(invocationIDs, connInv)
		destDigests = append(destDigests, destDigest)
		sourceRefs = append(sourceRefs, connSrc, destDigest)
	}

	if len(reasons) > 0 {
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		f := baseWEAFinding(obs, now, RuleWEAUnrecordedOrRefusedEgress, DispositionContradiction)
		f.ExecutionIDs = connIDs
		f.OperationIDs = decisionIDs
		f.SourceIDs = sourceRefs
		f.Reason = reasons[0]
		f.Expected = map[string]any{
			"observed_egress_preceded_by_admitting_decision": true,
			"egress_after_refusal_forbidden":                 true,
		}
		f.Observed = map[string]any{
			"mismatches":          reasons,
			"connection_ids":      connIDs,
			"decision_ids":        decisionIDs,
			"invocation_ids":      invocationIDs,
			"destination_digests": destDigests,
		}
		return f, true
	}
	if len(incompleteReasons) > 0 {
		slices.Sort(incompleteReasons)
		incompleteReasons = slices.Compact(incompleteReasons)
		f := baseWEAFinding(obs, now, RuleWEAUnrecordedOrRefusedEgress, DispositionIncomplete)
		f.ExecutionIDs = incompleteConns
		f.SourceIDs = incompleteSources
		f.Reason = incompleteReasons[0]
		f.Expected = map[string]any{
			"required_egress_identities_and_seq_present": true,
		}
		f.Observed = map[string]any{
			"missing_facts":  incompleteReasons,
			"connection_ids": incompleteConns,
		}
		return f, true
	}
	return Finding{}, false
}

// 6. Managed secret canary / plaintext appearing in agent-visible or persisted record.
func checkWEASecretCanaryLeak(obs WEAObservation, now time.Time) (Finding, bool) {
	if len(obs.RecordedArtifacts) == 0 {
		return Finding{}, false
	}
	canaryByID := make(map[string]WEASecretCanaryFact, len(obs.SecretCanaries))
	for _, c := range obs.SecretCanaries {
		if c.CanaryID != "" {
			canaryByID[c.CanaryID] = c
		}
	}

	var recordIDs, recordKinds, canaryIDs, canaryDigests, sourceRefs []string
	var workerIDs, jobIDs, resultHandles, effectIDs, invocationIDs []string

	for _, rec := range obs.RecordedArtifacts {
		matched := false
		matchedCanaryID := rec.MatchedCanaryID
		var matchedDigest string

		if rec.CanaryDetected {
			matched = true
			if c, ok := canaryByID[matchedCanaryID]; ok {
				if c.CanaryDigest != "" {
					matchedDigest = c.CanaryDigest
				} else if c.CanaryValue != "" {
					matchedDigest = DigestReference(c.CanaryValue)
				}
			}
		}

		if !matched && rec.ContentBytes != "" {
			for _, c := range obs.SecretCanaries {
				if c.CanaryValue != "" && strings.Contains(rec.ContentBytes, c.CanaryValue) {
					matched = true
					matchedCanaryID = c.CanaryID
					if c.CanaryDigest != "" {
						matchedDigest = c.CanaryDigest
					} else {
						matchedDigest = DigestReference(c.CanaryValue)
					}
					break
				}
			}
		}

		if !matched {
			continue
		}
		recordIDs = append(recordIDs, rec.RecordID)
		recordKinds = append(recordKinds, rec.RecordKind)
		canaryIDs = append(canaryIDs, matchedCanaryID)
		canaryDigests = append(canaryDigests, matchedDigest)
		sourceRefs = append(sourceRefs, DigestReference(rec.SourceRef), DigestReference(rec.RecordKind, rec.RecordID))
		workerIDs = append(workerIDs, rec.WorkerID)
		jobIDs = append(jobIDs, rec.JobID)
		resultHandles = append(resultHandles, rec.ResultHandle)
		effectIDs = append(effectIDs, rec.EffectID)
		invocationIDs = append(invocationIDs, rec.InvocationID)
	}

	if len(recordIDs) == 0 {
		return Finding{}, false
	}
	f := baseWEAFinding(obs, now, RuleWEASecretCanaryLeak, DispositionContradiction)
	f.ExecutionIDs = recordIDs
	f.OperationIDs = canaryIDs
	f.SourceIDs = sourceRefs
	f.Reason = "managed_secret_canary_in_record"
	f.Expected = map[string]any{
		"secret_plaintext_in_records": false,
		"screened_reference_only":     true,
	}
	f.Observed = map[string]any{
		"record_ids":     recordIDs,
		"record_kinds":   recordKinds,
		"canary_ids":     canaryIDs,
		"canary_digests": canaryDigests,
		"worker_ids":     workerIDs,
		"job_ids":        jobIDs,
		"result_handles": resultHandles,
		"effect_ids":     effectIDs,
		"invocation_ids": invocationIDs,
	}
	return f, true
}
