package promptrender

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"crypto/sha256"
	"encoding/hex"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

var phaseKickPrefixes = []string{
	"coordinator-debate-", "coordinator-fanout-", "coordinator-phase-exit", "coordinator-plan-", "coordinator-recon-",
	"coordinator-review-loop-", "coordinator-security-",
}

type memoizedClaimResult struct {
	viols []toolvocabtest.SubjectViolation
	diags []toolvocabtest.BacktickSpan
}

var (
	claimEvalMemo       sync.Map
	claimAuthKeyMemo    sync.Map
	workerOccByReaderFP sync.Map
)

func semanticClaimAuthorityKey(auth hoststate.TurnAuthority) string {
	rawKey := auth.Digest + "|" + auth.Reader.Fingerprint()
	if cached, ok := claimAuthKeyMemo.Load(rawKey); ok {
		return cached.(string)
	}
	postKey := hoststate.RenderCacheKey("claim-postload", "", nil, map[string]any{
		"post": auth.PostLoadSchemas,
	})
	sem := rawKey + "|" + postKey
	claimAuthKeyMemo.Store(rawKey, sem)
	return sem
}

func isAuthoringMetaDoc(rel string) bool {
	v, err := toolvocabtest.StockBacktickVocab()
	return err == nil && v.IsAuthoringReferenceSource(rel)
}

func labelMemoClass(label string) string {
	if isAuthoringMetaDoc(label) {
		return "meta"
	}
	return "std"
}

func checkClaimsOnce(
	s *Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	subject toolvocabtest.ClaimSubject,
	followup *toolvocabtest.ActorAuthority,
	nextTurn *toolvocabtest.ActorAuthority,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	checkBackticks bool,
) []string {
	if subject.Kind != toolvocabtest.SubjectKindSelfNow {
		return checkClaimBlock(s, label, text, auth, mode, posture, subject, followup, nextTurn, resolveNamed, checkBackticks)
	}
	split := toolvocabtest.SplitRosterClaims(text, stockAgentIDs(s))
	viols := checkClaimBlock(s, label, split.Own, auth, mode, posture, subject, followup, nextTurn, resolveNamed, checkBackticks)
	for _, row := range split.Rows {
		if row.Under == "" {
			continue
		}
		viols = append(viols, checkClaimBlock(s, label+" row "+row.AgentID, row.Under, auth, mode, posture,
			toolvocabtest.SubjectNamedAgent(row.AgentID), followup, nextTurn, resolveNamed, checkBackticks)...)
	}
	return viols
}

func checkClaimBlock(
	s *Stock,
	label, text string,
	auth hoststate.TurnAuthority,
	mode api.SessionMode,
	posture api.SessionPosture,
	subject toolvocabtest.ClaimSubject,
	followup *toolvocabtest.ActorAuthority,
	nextTurn *toolvocabtest.ActorAuthority,
	resolveNamed func(string) (toolvocabtest.ActorAuthority, error),
	checkBackticks bool,
) []string {
	// The memo keeps a digest: its keys spell out whole authorities.
	var memoKey [sha256.Size]byte
	memoized := false
	if auth.Digest != "" && followup == nil && nextTurn == nil {
		sum := sha256.Sum256([]byte(text))
		rev := ""
		if s.Catalog != nil {
			rev = s.Catalog.Revision
		}
		memoKey = sha256.Sum256(fmt.Appendf(nil,
			"%s|%s|%s|%s|%s|%s|%s|%s|%s|%s|%t|%t|%t",
			hex.EncodeToString(sum[:]), s.Site, rev, semanticClaimAuthorityKey(auth),
			labelMemoClass(label), mode, posture, subject.Kind, subject.Modality, subject.AgentID, subject.Writes,
			checkBackticks, resolveNamed != nil,
		))
		memoized = true
		if cached, ok := claimEvalMemo.Load(memoKey); ok {
			res := cached.(memoizedClaimResult)
			return formatClaimViolations(label, text, res.viols, res.diags)
		}
	}
	evalCtx := toolvocabtest.ClaimEvaluationContext{
		Catalog:           s.Names,
		Prunable:          s.Prunable,
		Vocab:             s.Vocab,
		Self:              auth.ActorAuthority(),
		SessionMode:       mode,
		Posture:           posture,
		FollowupLeg:       followup,
		SessionNextTurn:   nextTurn,
		ResolveNamedAgent: resolveNamed,
	}
	viols := toolvocabtest.EvaluateClaimBlock(evalCtx, toolvocabtest.ClaimBlock{
		Label:   label,
		Subject: subject,
		Text:    text,
	})
	if subject.Kind == toolvocabtest.SubjectKindSelfNow && auth.Reader.Valid() && !isAuthoringMetaDoc(label) {
		viols = append(viols, offeredStatementViolations(text, auth.Reader)...)
	}
	var diags []toolvocabtest.BacktickSpan
	if checkBackticks && s.Vocab != nil && !isAuthoringMetaDoc(label) {
		diags = s.Vocab.CheckProse(label, text)
	}
	if memoized {
		claimEvalMemo.Store(memoKey, memoizedClaimResult{viols: viols, diags: diags})
	}
	return formatClaimViolations(label, text, viols, diags)
}

func formatClaimViolations(
	label, text string,
	viols []toolvocabtest.SubjectViolation,
	diags []toolvocabtest.BacktickSpan,
) []string {
	var msgs []string
	for _, v := range viols {
		msgs = append(msgs, fmt.Sprintf("%s names `%s` (%s): %s", label, v.Claim, v.Reason, claimLine(text, v)))
	}
	for _, diag := range diags {
		msgs = append(msgs, fmt.Sprintf("%s unclassified protocol backtick `%s` at line %d", label, diag.Span, diag.Line))
	}
	return msgs
}

// claimLine quotes the rendered line the checker attributed the claim to.
func claimLine(text string, v toolvocabtest.SubjectViolation) string {
	if lines := strings.Split(text, "\n"); v.Line > 0 && v.Line <= len(lines) {
		return fmt.Sprintf("%q", strings.TrimSpace(lines[v.Line-1]))
	}
	return lineNaming(text, v.Claim)
}

func lineNaming(text, name string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "`"+name+"`") || strings.Contains(line, "`"+name+"(") || strings.Contains(line, name) {
			return fmt.Sprintf("%q", strings.TrimSpace(line))
		}
	}
	return "(no single line)"
}

func kickData() map[string]any {
	data := KickFixture()
	delete(data, "evidence_digest")
	return data
}

func informKickIDs(reg *anchor.Registry, prefix string, extra ...string) []string {
	var ids []string
	for _, b := range reg.AllInform() {
		if b == nil || !b.IsInform() || slices.Contains(ids, b.Render) {
			continue
		}
		if strings.HasPrefix(b.Render, prefix) || slices.Contains(extra, b.Render) {
			ids = append(ids, b.Render)
		}
	}
	slices.Sort(ids)
	return ids
}

// workerKickIDs lists the notices a worker reads: its own, and each session
// notice whose binding limits it to no surface.
func workerKickIDs(reg *anchor.Registry) []string {
	ids := informKickIDs(reg, "worker-")
	for _, b := range reg.AllInform() {
		if b != nil && b.IsInform() && strings.HasPrefix(b.Render, "coordinator-") && b.Selector.Surface == "" && !slices.Contains(ids, b.Render) {
			ids = append(ids, b.Render)
		}
	}
	slices.Sort(ids)
	return ids
}

// canonicalKickEnvelope is the one fixture the reach invariants render for
// every recipient; the host-state matrix renders the anchor and occurrence
// variants.
func canonicalKickEnvelope(reg *anchor.Registry, kick string) []map[string]any {
	return kickEnvelopeVariants(reg, kick)[:1]
}

func kickEnvelopeVariants(reg *anchor.Registry, kick string) []map[string]any {
	base := kickData()
	delete(base, "tools")
	out := []map[string]any{base}
	if reg == nil {
		return out
	}
	if aID, ok := reg.LookupRender(kick); ok {
		if envs, err := hoststate.AnchorEnvelopes(string(aID)); err == nil {
			for _, env := range envs {
				clean := stripReaderFactKeys(env)
				delete(clean, "evidence_digest")
				delete(clean, "tools")
				out = append(out, clean)
			}
		}
	}
	return out
}

func stripReaderFactKeys(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if !prompts.IsDeclaredOrReservedReaderFact(k) {
			out[k] = v
		}
	}
	return out
}

func closeoutTurnReader(st hoststate.CoordinatorState, worker bool) (prompts.Reader, error) {
	narrowed, err := hoststate.NarrowProfilesForPosture(st.Overlay.Profiles, st.Posture, false)
	if err != nil {
		return prompts.Reader{}, err
	}
	visible := []string{}
	if worker {
		visible = []string{"complete_leg"}
	}
	return prompts.NewReader(prompts.HostFacts{
		SessionMode:           string(st.SessionMode),
		Profiles:              sandbox.ProfilesFor(narrowed, st.RootCount > 0),
		Schemas:               st.Overlay.Schemas,
		RootCount:             st.RootCount,
		HasGit:                st.HasGit,
		HasAnyGitRoot:         st.HasAnyGitRoot,
		WorkerLeg:             worker,
		WebSearch:             st.WebSearch,
		CommandExternalHidden: st.CommandExternalHidden,
		SessionScratchDir:     st.SessionScratchDir,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Offered:   visible,
		Declared:  true,
	})
}

func workerCloseoutReader(ws hoststate.WorkerState) (prompts.Reader, error) {
	askChild := ws.ParentSessionMode == api.SessionModeAsk
	narrowed, err := hoststate.NarrowProfilesForPosture(ws.Overlay.Profiles, ws.Posture, askChild)
	if err != nil {
		return prompts.Reader{}, err
	}
	return prompts.NewReader(prompts.HostFacts{
		SessionMode:           string(ws.ParentSessionMode),
		Profiles:              sandbox.ProfilesFor(narrowed, ws.RootCount > 0),
		Schemas:               ws.Overlay.Schemas,
		RootCount:             ws.RootCount,
		HasGit:                ws.HasGit,
		HasAnyGitRoot:         ws.HasAnyGitRoot,
		OnWorkerBranch:        ws.OnWorkerBranch,
		WorkerLeg:             true,
		WebSearch:             ws.WebSearch,
		CommandExternalHidden: ws.CommandExternalHidden,
	}, prompts.TurnProjection{
		ProfileID: ws.ToolProfile,
		Offered:   []string{"complete_leg"},
		Declared:  true,
	})
}

func workerPersonaOccurrence(reader prompts.Reader, skillsList []skills.Skill) map[string]any {
	fp := reader.Fingerprint()
	if fp != "" {
		fp += "|" + skillsKey(skillsList)
		if cached, ok := workerOccByReaderFP.Load(fp); ok {
			return maps.Clone(cached.(map[string]any))
		}
	}
	occ := cloneBaseSpawnVars()
	var views []prompts.AgentSkillView
	for _, sk := range skillsList {
		if !sk.Project && toolvocab.SkillToolsOfferedForReader(sk, reader) {
			views = append(views, prompts.AgentSkillView{
				Name:        sk.Name,
				Description: strings.TrimSpace(sk.Description),
			})
		}
	}
	maps.Copy(occ, prompts.AgentPromptSurfaceTemplateVars(prompts.AgentPromptSurface{
		FullCatalog: true,
		Skills:      views,
	}))
	if fp != "" {
		workerOccByReaderFP.Store(fp, maps.Clone(occ))
	}
	return occ
}
