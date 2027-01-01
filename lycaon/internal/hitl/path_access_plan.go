package hitl

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrPathRungsInvalid is returned when approval-time path_rungs do not match
// the plan's path_subjects (missing/extra entry, out of range, or non-zero on
// an exact subject).
var ErrPathRungsInvalid = errors.New("path_rungs invalid for plan path_subjects")

// ApprovalPathSubject is one canonical filesystem subject on a path_access plan.
type ApprovalPathSubject struct {
	Requested string           `json:"requested,omitempty"`
	Path      string           `json:"path"`
	Access    pathgrant.Access `json:"access"`
	Folder    bool             `json:"folder,omitempty"`
	Exact     bool             `json:"exact,omitempty"`
	Create    []string         `json:"create,omitempty"`
}

// maxLastingPathSubjects bounds the files a card offers to keep open. A larger
// action is allowed once; nobody chooses a folder for each of its files.
const maxLastingPathSubjects = 32

// PathAccessPlanOption configures optional presentation and gate metadata on
// PathAccessPlan without complicating the canonical two-argument signature.
type PathAccessPlanOption func(*pathAccessPlanConfig)

type pathAccessPlanConfig struct {
	decision        *gate.Decision
	reuseCeiling    gate.Scope
	hasReuseCeiling bool
	tool            string
	command         string
	consequenceBand api.ConsequenceBand
	consequenceCode api.ConsequenceCode
	approvalRules   []ApprovalRuleMatch
	creations       map[string][]ApprovedWriteRootCreation
	quietOptions    []ApprovalOption
	afterRefusal    bool
	programRead     *OptionCopy
	row             *RowOperation
}

// withPathRow states the row change that needs the access, if it is one.
func withPathRow(row *RowOperation) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.row = row
	}
}

// WithPathProgramRead words "Allow once" for a read that the later commands of
// the program share. It applies only where ProgramReads names such a read.
func WithPathProgramRead(copy *OptionCopy) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.programRead = copy
	}
}

// WithPathDecision attaches the gate decision that raised the path_access card.
func WithPathDecision(decision *gate.Decision) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.decision = decision
		if decision != nil {
			cfg.reuseCeiling = decision.Reuse().Scope
			cfg.hasReuseCeiling = true
		}
	}
}

// WithPathReuseCeiling caps the durable durations selectable on the card.
func WithPathReuseCeiling(ceiling gate.Scope) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.reuseCeiling = ceiling
		cfg.hasReuseCeiling = true
	}
}

// WithPathPresentation attaches tool, command, consequence, and rule context.
func WithPathPresentation(tool, command string, band api.ConsequenceBand, code api.ConsequenceCode, rules []ApprovalRuleMatch) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.tool = strings.TrimSpace(tool)
		cfg.command = strings.TrimSpace(command)
		cfg.consequenceBand = band
		cfg.consequenceCode = code
		cfg.approvalRules = append([]ApprovalRuleMatch(nil), rules...)
	}
}

// WithPathCreations attaches reviewed parent-bound creation entries keyed by
// subject canonical path.
func WithPathCreations(subjectPath string, entries []ApprovedWriteRootCreation) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		if len(entries) == 0 {
			return
		}
		if cfg.creations == nil {
			cfg.creations = make(map[string][]ApprovedWriteRootCreation)
		}
		cfg.creations[subjectPath] = append([]ApprovedWriteRootCreation(nil), entries...)
	}
}

// WithPathAfterRefusal disables the single-use "Allow once" duration because
// the command that triggered the refusal has already finished.
func WithPathAfterRefusal(afterRefusal bool) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.afterRefusal = afterRefusal
	}
}

// WithPathQuietOptions appends host-minted quiet options to the plan.
func WithPathQuietOptions(options []ApprovalOption) PathAccessPlanOption {
	return func(cfg *pathAccessPlanConfig) {
		cfg.quietOptions = append(cfg.quietOptions, options...)
	}
}

// PathAccessPlan builds the single unified file access approval plan (D9).
// It mints one option per duration (once, chat, day, project, device), each
// bound to an authority template whose path is resolved from path_rungs at
// approval time. Chat is recommended, at rung 0.
func PathAccessPlan(subjects []pathgrant.Subject, action ProposedAction, opts ...PathAccessPlanOption) (*ApprovalPlan, error) {
	if len(subjects) == 0 {
		return nil, fmt.Errorf("path access plan requires at least one subject")
	}
	var cfg pathAccessPlanConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	wireSubjects := make([]ApprovalPathSubject, 0, len(subjects))
	targets := make([]ApprovalTarget, 0, len(subjects))
	for _, s := range subjects {
		if !s.Access.Valid() {
			return nil, fmt.Errorf("path subject %q has invalid access %q", s.Path, s.Access)
		}
		canon := pathgrant.Canonical(s.Path)
		if canon == "" || canon != s.Path {
			return nil, fmt.Errorf("path subject %q is not canonical", s.Path)
		}
		if len(canon) > pathgrant.MaxCanonicalPathBytes {
			return nil, fmt.Errorf("path subject %q exceeds %d bytes", canon, pathgrant.MaxCanonicalPathBytes)
		}
		wireSubjects = append(wireSubjects, ApprovalPathSubject{
			Requested: s.Requested,
			Path:      s.Path,
			Access:    s.Access,
			Folder:    s.Folder,
			Exact:     s.Exact,
			Create:    append([]string(nil), s.Create...),
		})
		details := map[string]any{
			"access": string(s.Access),
			"folder": s.Folder,
			"exact":  s.Exact,
		}
		if len(s.Create) > 0 {
			if len(cfg.creations[s.Path]) == 0 {
				if _, err := ApprovedCreationsForSubject(s); err != nil {
					return nil, err
				}
			}
			details["create"] = append([]string(nil), s.Create...)
		}
		if s.Access == pathgrant.AccessWrite {
			if protectedWithin := confine.ProtectedPathsWithin(s.Path); len(protectedWithin) > 0 {
				details["protected_paths_within"] = protectedWithin
			}
		}
		targets = append(targets, ApprovalTarget{
			Kind:    api.ApprovalTargetKindPath,
			Label:   s.Path,
			Details: details,
		})
	}

	title := pathAccessTitle(wireSubjects)
	primaryGate, cited, reasons := pathAccessGateFacts(cfg.decision, wireSubjects)
	tool := cfg.tool
	if tool == "" {
		tool = presentedTool(action)
	}
	command := cfg.command
	if command == "" {
		command = action.Presentation.Command
	}

	ceiling := gate.ScopeDevice
	if cfg.hasReuseCeiling {
		ceiling = cfg.reuseCeiling
	}
	options := pathAccessDurationOptions(wireSubjects, PathRuleKeys(cfg.approvalRules), action, ceiling, cfg.creations)
	if len(wireSubjects) > maxLastingPathSubjects {
		options = options[:1]
	}
	if cfg.afterRefusal {
		for i := range options {
			if options[i].Rung == ApprovalRungOnce {
				options[i].Disabled = true
				options[i].Note = "This command has already finished; choose a duration for future commands."
			}
		}
	}
	if reads := ProgramReads(action, cfg.decision); cfg.programRead != nil && len(reads) > 0 {
		words := *cfg.programRead
		if words.Sensitive != nil && slices.ContainsFunc(reads, func(read ProgramRead) bool { return read.Sensitive }) {
			words = *words.Sensitive
		}
		options[0].Coverage, options[0].ExpiresWhen, options[0].ReaskWhen = words.Coverage, words.ExpiresWhen, words.ReaskWhen
	}
	options = append(options, cfg.quietOptions...)

	ifWrong := ""
	if cfg.row != nil {
		targets, ifWrong = append(targets, cfg.row.target()), cfg.row.IfWrong
	}
	subject := ApprovalSubject{
		Kind:    ApprovalSubjectPathAccess,
		Title:   title,
		Targets: targets,
	}
	presentation := ApprovalPresentation{
		Action:          title,
		Tool:            tool,
		Command:         command,
		Who:             "this chat and its workers",
		IfWrong:         ifWrong,
		Lead:            leadFact(primaryGate, cited),
		Gate:            primaryGate,
		Cited:           cited,
		ApprovalRules:   cfg.approvalRules,
		ConsequenceBand: string(cfg.consequenceBand),
		ConsequenceCode: string(cfg.consequenceCode),
	}

	return NewApprovalPlanWithPathSubjects(action, ApprovalStagePreSpawn, subject, presentation, reasons, options, wireSubjects, FaceContext{})
}

func cloneApprovalPathSubjects(in []ApprovalPathSubject) []ApprovalPathSubject {
	if len(in) == 0 {
		return nil
	}
	out := make([]ApprovalPathSubject, len(in))
	for i, s := range in {
		s.Create = append([]string(nil), s.Create...)
		out[i] = s
	}
	return out
}

// PathRuleKeys name the path rules among rules.
func PathRuleKeys(rules []ApprovalRuleMatch) []string {
	var out []string
	for _, rule := range rules {
		if rule.Category == string(ApprovalGrantCategoryPath) {
			out = append(out, pathrule.Key(rule.Folder, rule.Pattern))
		}
	}
	return out
}

func pathAccessTitle(subjects []ApprovalPathSubject) string {
	hasRead, hasWrite, hasExact := false, false, false
	allFolders := len(subjects) > 0
	for _, s := range subjects {
		if s.Access == pathgrant.AccessWrite {
			hasWrite = true
		} else {
			hasRead = true
		}
		if s.Exact {
			hasExact = true
		}
		if !s.Folder {
			allFolders = false
		}
	}
	switch {
	case hasWrite && !hasRead && hasExact && allFolders:
		return "Write in a folder of key or credential files"
	case hasWrite && !hasRead && hasExact:
		return "Write a key or credential file"
	case hasWrite && !hasRead:
		return "Write outside the project"
	case hasRead && !hasWrite && hasExact && allFolders:
		return "Read a folder of key or credential files"
	case hasRead && !hasWrite && hasExact:
		return "Read a key or credential file"
	case hasRead && !hasWrite:
		return "Read outside the project"
	case hasExact:
		return "Read and write files, including a key or credential file"
	default:
		return "Read and write files outside the project"
	}
}

func pathAccessGateFacts(decision *gate.Decision, subjects []ApprovalPathSubject) (api.ApprovalGate, []PresentedFact, []api.ApprovalGate) {
	if decision != nil {
		primary, cited, reasons := PresentDecision(decision)
		if gate.IsKnown(primary) && len(cited) > 0 && len(reasons) > 0 {
			return primary, cited, reasons
		}
	}
	primary := api.GateOutsideRootsRead
	for _, s := range subjects {
		if s.Exact {
			primary = api.GateSensitiveLocation
			break
		}
		if s.Access == pathgrant.AccessWrite {
			primary = api.GateOutsideRootsWrite
		}
	}
	cited := make([]PresentedFact, 0, len(subjects))
	for _, s := range subjects {
		cited = append(cited, PresentedFact{
			Gate:   primary,
			Key:    "file.path",
			Value:  s.Path,
			Source: "action",
		})
	}
	return primary, cited, []api.ApprovalGate{primary}
}

func pathAccessDurationOptions(
	subjects []ApprovalPathSubject,
	rules []string,
	action ProposedAction,
	ceiling gate.Scope,
	creations map[string][]ApprovedWriteRootCreation,
) []ApprovalOption {
	type durationSpec struct {
		id      string
		rung    ApprovalOptionRung
		scope   ApprovalGrantScope
		ttl     time.Duration
		title   string
		expires string
	}

	dayScope := ApprovalGrantScopeChat
	dayExpires := ExpiresIn1DayOrChatDeleted
	if action.Scope.HasProjectIdentity() && reuseScopeAllows(ApprovalGrantScopeProject, ceiling) {
		dayScope = ApprovalGrantScopeProject
		dayExpires = ExpiresIn1DayOrRevoked
	}

	specs := []durationSpec{
		{id: "path_access_day", rung: ApprovalRungDay, scope: dayScope, ttl: time.Duration(DayRungTTLSeconds) * time.Second, title: TitleAllowFor1Day, expires: dayExpires},
		{id: "path_access_chat", rung: ApprovalRungChat, scope: ApprovalGrantScopeChat, ttl: 0, title: TitleAllowForThisChat, expires: ExpiresWhenChatDeleted},
		{id: "path_access_project", rung: ApprovalRungProject, scope: ApprovalGrantScopeProject, ttl: ProjectLeaseDuration, title: TitleAllowForThisProject, expires: ExpiresIn7DaysOrRevoked},
		{id: "path_access_device", rung: ApprovalRungDevice, scope: ApprovalGrantScopeDevice, ttl: DeviceLeaseDuration, title: TitleAllowOnThisDevice, expires: ExpiresIn30DaysOrRevoked},
	}

	once := CurrentActionOption()
	once.ID = "path_access_once"
	options := make([]ApprovalOption, 0, 1+len(specs))
	options = append(options, once)

	reaskWhen := pathAccessReaskWhen(subjects)
	baseCoverage := pathAccessTemplateCoverage(subjects)
	now := time.Now().UTC()

	for _, spec := range specs {
		note := ""
		switch {
		case spec.rung == ApprovalRungChat:
			if ceiling == gate.ScopeNone {
				note = NoteEndsWithChat
			}
		case spec.rung == ApprovalRungDay:
			if ceiling == gate.ScopeNone {
				note = NoteEndsWithChat
			}
		case !action.Scope.HasProjectIdentity():
			note = NoteNoProjectOpen
		case !reuseScopeAllows(spec.scope, ceiling):
			note = NoteEndsWithChat
		}

		var expiresAt *time.Time
		ttlSeconds := 0
		if spec.ttl > 0 && spec.rung == ApprovalRungDay {
			ttlSeconds = int(spec.ttl / time.Second)
		} else if spec.ttl > 0 {
			expires := now.Add(spec.ttl)
			expiresAt = &expires
		}

		coverage := baseCoverage
		if spec.rung == ApprovalRungDevice {
			coverage = baseCoverage + DeviceCoverageSuffix
		}

		deltas := make([]ApprovalAuthorityDelta, 0, len(subjects))
		for _, subj := range subjects {
			predicatePath := pathgrant.Path{
				Path:   subj.Path,
				Access: subj.Access,
				Tree:   subj.Folder,
				Rules:  rules,
			}
			grant := ApprovalGrant{
				ID:            pathGrantID(action, predicatePath, subj.Requested, spec.scope, spec.rung),
				Scope:         spec.scope,
				Predicate:     ApprovalGrantPredicate{Category: ApprovalGrantCategoryPath, Pattern: subj.Path, Path: &predicatePath},
				ChatSessionID: action.Scope.ChatSession(),
				ProjectID:     action.Scope.ProjectID,
				ProjectDir:    action.Scope.ProjectDir,
				Title:         spec.title,
				Coverage:      pathCoverageFor(predicatePath),
				GrantedAt:     now,
				ExpiresAt:     expiresAt,
				TTLSeconds:    ttlSeconds,
				ExpiresWhen:   spec.expires,
				ReaskWhen:     reaskWhen,
				ApprovedPath:  subj.Requested,
				Source:        "checkpoint",
			}
			delta := ApprovalAuthorityDelta{
				Kind:       AuthorityGrant,
				Grant:      &grant,
				TTLSeconds: ttlSeconds,
			}
			if entries := creations[subj.Path]; len(entries) > 0 {
				delta.CreateDirectories = append([]ApprovedWriteRootCreation(nil), entries...)
			}
			deltas = append(deltas, delta)
		}

		opt := ApprovalOption{
			ID:             spec.id,
			Kind:           ApprovalOptionLease,
			Rung:           spec.rung,
			Scope:          spec.scope,
			Title:          spec.title,
			Coverage:       coverage,
			ExpiresWhen:    spec.expires,
			ReaskWhen:      reaskWhen,
			DecisionAction: ApprovalOptionApprove,
			Authority:      deltas,
		}
		if note != "" {
			opt.Disabled = true
			opt.Note = note
		}
		options = append(options, opt)
	}
	return options
}

func reuseScopeAllows(scope ApprovalGrantScope, ceiling gate.Scope) bool {
	rank := func(s string) int {
		switch s {
		case string(gate.ScopeNone):
			return 0
		case string(ApprovalGrantScopeChat):
			return 1
		case string(ApprovalGrantScopeProject):
			return 2
		case string(ApprovalGrantScopeDevice):
			return 3
		default:
			return 0
		}
	}
	return rank(string(scope)) <= rank(string(ceiling))
}

func pathAccessReaskWhen(subjects []ApprovalPathSubject) string {
	for _, s := range subjects {
		if s.Folder {
			return ReaskWhenOutsideFolder
		}
	}
	return ReaskWhenDifferentPath
}

func pathAccessTemplateCoverage(subjects []ApprovalPathSubject) string {
	parts := make([]string, 0, len(subjects))
	for _, s := range subjects {
		parts = append(parts, pathCoverageFor(pathgrant.Path{
			Path:   s.Path,
			Access: s.Access,
			Tree:   s.Folder,
		}))
	}
	return strings.Join(parts, " · ")
}

func pathCoverageFor(p pathgrant.Path) string {
	if p.Access == pathgrant.AccessWrite {
		if p.Tree {
			return "writes anything in `" + p.Path + "`"
		}
		return CoverageWritesTo(p.Path)
	}
	if p.Tree {
		return CoverageReadsOfTree(p.Path)
	}
	return CoverageReadsOf(p.Path)
}

func pathGrantID(action ProposedAction, p pathgrant.Path, named string, scope ApprovalGrantScope, rung ApprovalOptionRung) string {
	shape := "exact"
	if p.Tree {
		shape = "tree"
	}
	parts := []string{
		string(scope), string(rung), string(ApprovalGrantCategoryPath), p.Path, string(p.Access), shape,
		action.Scope.ChatSession(), action.Scope.ProjectID, strings.Join(p.Rules, "\x00"),
	}
	// Two links to one file are approved each by its own name.
	if link := pathgrant.NamedLink(named, p.Path); link != "" {
		parts = append(parts, link)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "grant_" + hex.EncodeToString(sum[:8])
}

// pathAncestors returns the rung chain for canonical path p:
// index 0 is p, index 1 is parent(p), ..., last index is "/".
func pathAncestors(canonical string) []string {
	rungs := []string{canonical}
	for cur := canonical; ; {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		rungs = append(rungs, parent)
		cur = parent
	}
	return rungs
}

// materializePathRungs validates path_rungs against plan.PathSubjects (I9) and
// materializes each path-grant template delta to the chosen ancestor rung.
func materializePathRungs(plan *ApprovalPlan, option ApprovalOption, rungs []int) (ApprovalOption, error) {
	if plan == nil || len(plan.PathSubjects) == 0 {
		if len(rungs) != 0 {
			return ApprovalOption{}, fmt.Errorf("%w: unexpected path_rungs for plan without path_subjects", ErrPathRungsInvalid)
		}
		return option, nil
	}
	if len(rungs) != len(plan.PathSubjects) {
		return ApprovalOption{}, fmt.Errorf("%w: got %d entries, want %d", ErrPathRungsInvalid, len(rungs), len(plan.PathSubjects))
	}

	type resolvedRung struct {
		subject ApprovalPathSubject
		rung    int
		path    string
		tree    bool
	}
	resolved := make([]resolvedRung, len(plan.PathSubjects))
	for i, subj := range plan.PathSubjects {
		rung := rungs[i]
		ancestors := pathAncestors(subj.Path)
		depth := len(ancestors) - 1
		if rung < 0 || rung > depth {
			return ApprovalOption{}, fmt.Errorf("%w: subject %d rung %d out of range [0, %d]", ErrPathRungsInvalid, i, rung, depth)
		}
		if subj.Exact && rung != 0 {
			return ApprovalOption{}, fmt.Errorf("%w: subject %d is exact and requires rung 0, got %d", ErrPathRungsInvalid, i, rung)
		}
		resolved[i] = resolvedRung{
			subject: subj,
			rung:    rung,
			path:    ancestors[rung],
			tree:    rung > 0 || subj.Folder,
		}
	}

	if option.Kind == ApprovalOptionCurrentAction {
		return option, nil
	}

	out := option
	out.Authority = make([]ApprovalAuthorityDelta, len(option.Authority))
	subjIdx := 0
	for i, delta := range option.Authority {
		if delta.Kind != AuthorityGrant || delta.Grant == nil || delta.Grant.Predicate.Path == nil {
			out.Authority[i] = delta
			continue
		}
		if subjIdx >= len(resolved) {
			return ApprovalOption{}, fmt.Errorf("%w: option %q has more path grant templates than subjects", ErrPathRungsInvalid, option.ID)
		}
		chosen := resolved[subjIdx]
		subjIdx++

		if delta.Grant.Predicate.Path.Access != chosen.subject.Access {
			return ApprovalOption{}, fmt.Errorf("%w: option %q template access %q differs from subject %d access %q",
				ErrPathRungsInvalid, option.ID, delta.Grant.Predicate.Path.Access, subjIdx-1, chosen.subject.Access)
		}
		for _, entry := range delta.CreateDirectories {
			if !slices.Contains(chosen.subject.Create, entry.Path) || !confine.PathAtOrUnder(chosen.subject.Path, entry.Path) {
				return ApprovalOption{}, fmt.Errorf("%w: creation entry %q is outside subject %d missing parents",
					ErrPathRungsInvalid, entry.Path, subjIdx-1)
			}
		}

		chosenPath := chosen.path
		if rawPath := delta.Grant.Predicate.Path.Path; rawPath != "" && strings.ToValidUTF8(rawPath, "\ufffd") == chosen.subject.Path {
			rawAncestors := pathAncestors(rawPath)
			if chosen.rung < len(rawAncestors) {
				chosenPath = rawAncestors[chosen.rung]
			}
		}

		grantCopy := *delta.Grant
		p := pathgrant.Path{
			Path:   chosenPath,
			Access: chosen.subject.Access,
			Tree:   chosen.tree,
			Rules:  delta.Grant.Predicate.Path.Rules,
		}
		grantCopy.Predicate.Path = &p
		grantCopy.Predicate.Pattern = chosenPath
		if chosen.rung > 0 {
			grantCopy.ApprovedPath = ""
		} else if req := chosen.subject.Requested; strings.TrimSpace(req) != "" && req != chosenPath {
			grantCopy.ApprovedPath = req
		} else if grantCopy.ApprovedPath == chosenPath {
			grantCopy.ApprovedPath = ""
		}
		grantCopy.Coverage = pathCoverageFor(p)
		if option.Rung == ApprovalRungDevice {
			grantCopy.Coverage += DeviceCoverageSuffix
		}
		actionScope := ProposedAction{Scope: ActionScope{
			SessionID:     grantCopy.ChatSessionID,
			RootSessionID: grantCopy.ChatSessionID,
			ProjectID:     grantCopy.ProjectID,
			ProjectDir:    grantCopy.ProjectDir,
		}}
		grantCopy.ID = pathGrantID(actionScope, p, grantCopy.ApprovedPath, grantCopy.Scope, option.Rung)
		delta.Grant = &grantCopy
		out.Authority[i] = delta
	}
	if option.Kind == ApprovalOptionLease && subjIdx != len(resolved) {
		return ApprovalOption{}, fmt.Errorf("%w: option %q has %d path grant templates, want %d",
			ErrPathRungsInvalid, option.ID, subjIdx, len(resolved))
	}
	return out, nil
}

// SelectedFileSubjects binds every crossing a filesystem decision asks about to
// its reviewed operand. It returns none when one of them has no absolute path.
func SelectedFileSubjects(action ProposedAction, file gate.FileTarget) ([]pathgrant.Subject, error) {
	var subjects []pathgrant.Subject
	for _, target := range append([]gate.FileTarget{file}, file.Others...) {
		if !filepath.IsAbs(target.Path) {
			return nil, nil
		}
		subject, ok := selectedFileSubject(action, target)
		if !ok {
			return nil, errors.New("selected file no longer matches the reviewed action")
		}
		subjects = append(subjects, subject)
	}
	var out []pathgrant.Subject
	for i, subject := range subjects {
		// Writing a file includes reading it.
		if !slices.ContainsFunc(subjects, func(other pathgrant.Subject) bool {
			return other.Path == subject.Path && other.Access != subject.Access && other.Access.Permits(subject.Access)
		}) && !slices.ContainsFunc(subjects[:i], func(other pathgrant.Subject) bool {
			return other.Path == subject.Path && other.Access == subject.Access
		}) {
			out = append(out, subject)
		}
	}
	return out, nil
}

func selectedFileSubject(action ProposedAction, target gate.FileTarget) (pathgrant.Subject, bool) {
	var access pathgrant.Access
	switch target.Mode {
	case gate.ModeRead:
		access = pathgrant.AccessRead
	case gate.ModeWrite:
		access = pathgrant.AccessWrite
	default:
		return pathgrant.Subject{}, false
	}
	if action.Invocation.NativePathTargets != nil {
		if !slices.ContainsFunc(action.Invocation.NativePathTargets, func(operand NativePathTarget) bool {
			return operand.Path == target.Path && operand.Write == (access == pathgrant.AccessWrite)
		}) {
			return pathgrant.Subject{}, false
		}
	} else if !slices.ContainsFunc(action.Invocation.Files, func(path string) bool {
		return path == target.Path
	}) {
		return pathgrant.Subject{}, false
	}
	subject, err := pathgrant.FileToolSubject(action.Invocation.Tool, target.Path, access, target.Exists)
	return subject, err == nil
}

// ProgramRead is one place an answer opened for the rest of a program.
type ProgramRead struct {
	Place pathgrant.Path
	// Sensitive marks a file that asks wherever it lies. Its answer holds for
	// commands that only read.
	Sensitive bool
	// entry is the file that stood there when the card was prepared.
	entry string
}

// Unchanged reports whether the place still is what the card showed. A folder
// stands for whatever it holds, and a file may have other content by now.
func (r ProgramRead) Unchanged() bool { return r.Place.Tree || entryAt(r.Place.Path) == r.entry }

// Again returns the read for the file that stands at the place now.
func (r ProgramRead) Again() ProgramRead {
	r.entry = entryAt(r.Place.Path)
	return r
}

// entryAt identifies the file at path; a missing one has no identity.
func entryAt(path string) string {
	identity, err := fspath.EntryIdentity(path)
	if err != nil {
		return ""
	}
	return identity
}

// ProgramReads names the places a yes to this decision opens for the rest of
// the program: those of a card that asks only about reading. A folder that
// merely holds a sensitive place counts; that place asks on its own. Of the
// sensitive places only a file that the card's own command reads and does
// nothing else with counts, never a folder. A card with any other reason
// answers its own action alone.
func ProgramReads(action ProposedAction, decision *gate.Decision) []ProgramRead {
	if decision == nil || decision.File == nil {
		return nil
	}
	if action.Invocation.EntryTool == "" && !toolcontract.IsClass(action.Invocation.Tool, toolcontract.ClassProgramExecution) {
		return nil
	}
	for _, reason := range decision.Gates() {
		if reason != api.GateOutsideRootsRead && reason != api.GateSensitiveLocation {
			return nil
		}
	}
	for _, target := range append([]gate.FileTarget{*decision.File}, decision.File.Others...) {
		if target.Mode != gate.ModeRead || asksItself(target) && (!action.Invocation.OnlyReads || !readsContent(action, target.Path)) {
			return nil
		}
	}
	reads, complete := namedReads(action, decision, false)
	if !complete {
		return nil
	}
	return reads
}

// NamedReads names the places a card shows for reading, whatever else it asks
// about. Another command may take these over from it and nothing more.
func NamedReads(action ProposedAction, decision *gate.Decision) []ProgramRead {
	reads, _ := namedReads(action, decision, false)
	return reads
}

// NamedReadsForStatement returns the read places named on a card for one
// statement so repeated executions of that exact statement (for example in a
// loop) reuse its answer while the file stays unchanged.
func NamedReadsForStatement(action ProposedAction, decision *gate.Decision) []ProgramRead {
	reads, _ := namedReads(action, decision, true)
	return reads
}

// Sensitive reads transfer only for individual files read for content. A command
// that also writes can reuse those answers only within the same statement.
func namedReads(action ProposedAction, decision *gate.Decision, sameStatement bool) (reads []ProgramRead, complete bool) {
	if decision == nil || decision.File == nil {
		return nil, true
	}
	subjects, err := SelectedFileSubjects(action, *decision.File)
	if err != nil {
		return nil, false
	}
	sensitive, complete := SensitiveSubjects(decision), true
	for _, subject := range subjects {
		if subject.Access != pathgrant.AccessRead {
			continue
		}
		read := ProgramRead{
			Place:     pathgrant.Path{Path: subject.Path, Access: pathgrant.AccessRead, Tree: subject.Folder},
			Sensitive: slices.Contains(sensitive, subject.Path),
		}
		if read.Sensitive && (subject.Folder || (!sameStatement && !action.Invocation.OnlyReads) || !readsContent(action, subject.Path)) {
			complete = false
			continue
		}
		reads = append(reads, read.Again())
	}
	return reads, complete
}

// asksItself reports a target that a sensitive place names, rather than one
// that merely holds such a place.
func asksItself(target gate.FileTarget) bool {
	return (target.Sensitive || target.ProtectedSubject) && !target.OnlyHolds
}

// SensitiveSubjects lists the canonical paths on a card that ask because of
// what they are.
func SensitiveSubjects(decision *gate.Decision) []string {
	if decision == nil || decision.File == nil {
		return nil
	}
	var paths []string
	for _, target := range append([]gate.FileTarget{*decision.File}, decision.File.Others...) {
		if asksItself(target) {
			paths = append(paths, pathgrant.Canonical(target.Path))
		}
	}
	return paths
}

// readsContent reports whether the action reads what the named file holds.
func readsContent(action ProposedAction, path string) bool {
	return !slices.ContainsFunc(action.Invocation.NativePathTargets, func(target NativePathTarget) bool {
		named := strings.TrimSpace(target.Path)
		return target.NamesOnly && (named == path || pathgrant.Canonical(named) == path)
	})
}
