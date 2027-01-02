package prompts

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func publishSessionScalars(sessionPub *ReaderSourcePublisher, host HostFacts, hasAnyGit bool) error {
	return firstErr(
		PublishReaderScalar(sessionPub, ReaderFactWebSearchEnabled, host.WebSearch),
		PublishReaderScalar(sessionPub, ReaderFactHasGit, host.HasGit),
		PublishReaderScalar(sessionPub, ReaderFactHasAnyGitRoot, hasAnyGit),
		PublishReaderScalar(sessionPub, ReaderFactOnWorkerBranch, host.OnWorkerBranch),
		PublishReaderScalar(sessionPub, ReaderFactWorkerLeg, host.WorkerLeg),
		PublishReaderScalar(sessionPub, ReaderFactReviewsConfinedWrites, host.ReviewsConfinedWrites),
		PublishReaderScalar(sessionPub, ReaderFactSessionMode, host.SessionMode),
		PublishReaderScalar(sessionPub, ReaderFactSessionScratchDir, strings.TrimSpace(host.SessionScratchDir)),
		PublishReaderScalar(sessionPub, ReaderFactRootCount, host.RootCount),
		PublishReaderScalar(sessionPub, ReaderFactClosedPersonalPlaces, host.ClosedPersonalPlaces),
		PublishReaderScalar(sessionPub, ReaderFactCommandExternalHidden, host.CommandExternalHidden),
	)
}

func publishReaderVision(bindings *ReaderBindingSet, role string, vision bool, out map[string]any) error {
	if bindings == nil {
		return fmt.Errorf("reader bindings: nil binding set")
	}
	pub, err := bindings.NewPublisher(role)
	if err != nil {
		return err
	}
	visionPub, err := pub.ForSource(readerSourceVision)
	if err != nil {
		return err
	}
	if err := PublishReaderScalar(visionPub, ReaderFactCapsVision, vision); err != nil {
		return err
	}
	pub.ApplyTo(out)
	return nil
}

func publishAllReaderFamilies(
	pub *ReaderPublisher,
	vocab ReaderFactVocabulary,
	webSearch bool,
	offeredSet, rawCanRequest, reachHeld, mints map[string]bool,
	readable, writable []string,
	deps *factToolRecorder,
) error {
	profileHasPub, err := pub.ForSource(readerSourceProfileHas)
	if err != nil {
		return err
	}
	if err := publishProfileHasFamily(profileHasPub, vocab, webSearch, offeredSet, deps); err != nil {
		return err
	}
	canRequestPub, err := pub.ForSource(readerSourceProfileCanRequest)
	if err != nil {
		return err
	}
	if err := publishProfileCanRequestFamily(canRequestPub, vocab, rawCanRequest); err != nil {
		return err
	}
	mintsPub, err := pub.ForSource(readerSourceMints)
	if err != nil {
		return err
	}
	if err := publishMintsFamily(mintsPub, vocab, mints); err != nil {
		return err
	}
	receiptPub, err := pub.ForSource(readerSourceReceiptKind)
	if err != nil {
		return err
	}
	if err := publishReceiptKindFamily(receiptPub, vocab); err != nil {
		return err
	}
	canRunPub, err := pub.ForSource(readerSourceCanRun)
	if err != nil {
		return err
	}
	if err := publishCanRunFamily(canRunPub, reachHeld, deps); err != nil {
		return err
	}
	canReadPub, err := pub.ForSource(readerSourceCanRead)
	if err != nil {
		return err
	}
	if err := publishCanReadFamily(canReadPub, readable, deps); err != nil {
		return err
	}
	canWritePub, err := pub.ForSource(readerSourceCanWrite)
	if err != nil {
		return err
	}
	if err := publishCanWriteFamily(canWritePub, writable, deps); err != nil {
		return err
	}
	rowFormPub, err := pub.ForSource(readerSourceRowForm)
	if err != nil {
		return err
	}
	if err := publishRowFormFamily(rowFormPub, vocab, writable, deps); err != nil {
		return err
	}
	taughtPub, err := pub.ForSource(readerSourceTaughtExample)
	if err != nil {
		return err
	}
	if err := publishTaughtExampleFamily(taughtPub, vocab); err != nil {
		return err
	}
	skillPub, err := pub.ForSource(readerSourceAgentHasSkill)
	if err != nil {
		return err
	}
	return publishAgentHasSkillFamily(skillPub, vocab, nil)
}

func publishProfileHasFamily(
	profileHasPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	webSearch bool,
	offeredSet map[string]bool,
	deps *factToolRecorder,
) error {
	seen := make(map[string]bool, len(vocab.Tools))
	for name := range vocab.Tools {
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		seen[name] = true
		offered := offeredSet[name]
		if !webSearch && (name == "fetch_url" || name == "web_search") {
			offered = false
		}
		if offered {
			deps.record("profile_has_"+name, name)
		}
		if err := PublishReaderFamilyMember(profileHasPub, ReaderFamilyProfileHas, name, offered); err != nil {
			return err
		}
	}
	for name, ok := range offeredSet {
		if !ok || seen[name] || !toolschema.ValidToolName(name) {
			continue
		}
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		offered := true
		if !webSearch && (name == "fetch_url" || name == "web_search") {
			offered = false
		}
		if offered {
			deps.record("profile_has_"+name, name)
		}
		if err := PublishReaderFamilyMember(profileHasPub, ReaderFamilyProfileHas, name, offered); err != nil {
			return err
		}
	}
	return nil
}

func publishProfileCanRequestFamily(
	canRequestPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	rawCanRequest map[string]bool,
) error {
	for name := range vocab.Tools {
		if err := PublishReaderFamilyMember(canRequestPub, ReaderFamilyProfileCanRequest, name, rawCanRequest[name]); err != nil {
			return err
		}
	}
	return nil
}

func publishMintsFamily(
	mintsPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	minted map[string]bool,
) error {
	for kind := range vocab.EvidenceKinds {
		if err := PublishReaderFamilyMember(mintsPub, ReaderFamilyMints, kind, minted[kind]); err != nil {
			return err
		}
	}
	return nil
}

func publishReceiptKindFamily(
	receiptPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
) error {
	kinds := evidence.ActiveBinding().ToolKinds()
	for name := range vocab.ReceiptTools {
		if err := PublishReaderFamilyMember(receiptPub, ReaderFamilyReceiptKind, name, kinds[name]); err != nil {
			return err
		}
	}
	return nil
}

func publishCanRunFamily(
	canRunPub *ReaderSourcePublisher,
	reachHeld map[string]bool,
	deps *factToolRecorder,
) error {
	for _, program := range toolcontract.DeclaredCommandPrograms() {
		reachable := deps.bool("can_run."+program, toolcontract.CommandLanguageReachable(program, reachHeld), "command")
		if err := PublishReaderFamilyMember(canRunPub, ReaderFamilyCanRun, program, reachable); err != nil {
			return err
		}
	}
	return nil
}

func publishCanReadFamily(
	canReadPub *ReaderSourcePublisher,
	readable []string,
	deps *factToolRecorder,
) error {
	for _, t := range recordrelations.QueryTables() {
		can := deps.bool("can_read."+t.Name, slices.Contains(readable, t.Name), "command")
		if err := PublishReaderFamilyMember(canReadPub, ReaderFamilyCanRead, t.Name, can); err != nil {
			return err
		}
	}
	return nil
}

func publishCanWriteFamily(
	canWritePub *ReaderSourcePublisher,
	writable []string,
	deps *factToolRecorder,
) error {
	for _, id := range recordrelations.WriteOperations() {
		name := recordOperationFact(id)
		can := deps.bool("can_write."+name, slices.Contains(writable, id), "command")
		if err := PublishReaderFamilyMember(canWritePub, ReaderFamilyCanWrite, name, can); err != nil {
			return err
		}
	}
	return nil
}

func publishRowFormFamily(
	rowFormPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	writable []string,
	deps *factToolRecorder,
) error {
	for column, spec := range vocab.RowForms {
		canWrite := false
		for _, op := range spec.Operations {
			if slices.Contains(writable, op) {
				canWrite = true
				break
			}
		}
		form := spec.Form
		if !canWrite {
			form = ""
		}
		deps.bool("row_form."+column, canWrite, "command")
		if err := PublishReaderFamilyMember(rowFormPub, ReaderFamilyRowForm, column, form); err != nil {
			return err
		}
	}
	return nil
}

func publishTaughtExampleFamily(
	taughtPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
) error {
	for id, command := range vocab.TaughtExamples {
		if err := PublishReaderFamilyMember(taughtPub, ReaderFamilyTaughtExample, id, command); err != nil {
			return err
		}
	}
	return nil
}

func publishAgentHasSkillFamily(
	skillPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	activeSkills map[string]bool,
) error {
	for _, key := range vocab.SkillKeys {
		if err := PublishReaderFamilyMember(skillPub, ReaderFamilyAgentHasSkill, key, activeSkills[key]); err != nil {
			return err
		}
	}
	return nil
}

func publishAgentSkillMembershipVars(bindings *ReaderBindingSet, role string, out map[string]any) error {
	if bindings == nil {
		return fmt.Errorf("reader bindings: nil binding set")
	}
	for k := range out {
		if strings.HasPrefix(k, agentSkillMembershipPrefix) {
			delete(out, k)
		}
	}
	pub, err := bindings.NewPublisher(role)
	if err != nil {
		return err
	}
	skillPub, err := pub.ForSource(readerSourceAgentHasSkill)
	if err != nil {
		return err
	}
	vocab := bindings.Vocabulary()
	active := make(map[string]bool)
	for _, skill := range agentSkillViewsFromVars(out) {
		if norm, ok := vocab.StockSkillKeys[strings.TrimSpace(skill.Name)]; ok {
			active[norm] = true
		}
	}
	if err := publishAgentHasSkillFamily(skillPub, vocab, active); err != nil {
		return err
	}
	pub.ApplyTo(out)
	return nil
}

func applyAgentSkillMembershipVars(eff *extpacks.EffectiveCatalog, data map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(data)+8)
	for key, value := range data {
		if strings.HasPrefix(key, agentSkillMembershipPrefix) {
			continue
		}
		out[key] = value
	}
	bindings, err := HostReaderBindings(eff)
	if err != nil {
		return nil, err
	}
	role := ReaderRoleWorker
	if isCoord, ok := ReaderFactIsCoordinator.Read(out); ok && isCoord {
		role = ReaderRoleCoordinator
	}
	if err := publishAgentSkillMembershipVars(bindings, role, out); err != nil {
		return nil, err
	}
	return out, nil
}
