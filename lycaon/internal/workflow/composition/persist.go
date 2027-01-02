package composition

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/pkg/api"
)

// PersistNotConfirmedError is returned when confirm is false without HITL approval.
type PersistNotConfirmedError struct{}

func (e *PersistNotConfirmedError) Error() string { return "persist not confirmed" }

// PersistRequest promotes a session workflow to the project overlay.
type PersistRequest struct {
	SessionID      string
	ProjectDir     string
	WorkflowID     string
	Version        string
	Confirm        bool
	Trigger        string
	SessionPosture api.SessionPosture
	CreatedBy      workflowdrafts.Actor
}

// PersistResult is a successful persist outcome.
type PersistResult struct {
	Path    string
	Summary api.WorkflowSummary
}

// Persister validates and writes session drafts to <overlay>/workflows/.
type Persister struct {
	// ModuleRoot mirrors Composer.ModuleRoot: a checkout root for `rules:` paths.
	ModuleRoot   string
	SessionStore workflowdrafts.Store
	Registry     *conditions.ConditionRegistry
	Obligations  workflowvalidation.ObligationSpecs
	Agents       orchestration.AgentRegistry
	Policy       *ComposePolicy
}

// Publication is a session draft that is checked and ready to be written into
// the project.
type Publication struct {
	ProjectDir string `json:"project_dir"`
	// Dir and Path are the folder and file, Path relative to the project.
	Dir     string                `json:"dir"`
	Path    string                `json:"path"`
	YAML    string                `json:"yaml"`
	Draft   workflowdrafts.Record `json:"draft"`
	Summary api.WorkflowSummary   `json:"summary"`
	// Trigger is the trigger in force once the file is published.
	Trigger string `json:"trigger,omitempty"`
	// Before is the file the publication replaces; Exists tells an empty file
	// from an absent one.
	Before []byte `json:"before,omitempty"`
	Exists bool   `json:"exists,omitempty"`
}

// File is the absolute path that Publish replaces.
func (p Publication) File() string { return filepath.Join(p.Dir, config.WorkflowManifestName) }

func (p Publication) target() fseffect.Location {
	return fseffect.Location{Root: p.Dir, Rel: config.WorkflowManifestName}
}

// Persist validates and atomically writes a session workflow to the project overlay.
func (p *Persister) Persist(ctx context.Context, req PersistRequest) (*PersistResult, error) {
	for {
		publication, err := p.Plan(ctx, req)
		if err != nil {
			return nil, err
		}
		if err := p.Publish(ctx, *publication); errors.Is(err, ErrManifestMoved) {
			continue
		} else if err != nil {
			return nil, err
		}
		if err := p.SessionStore.DeletePublished(context.WithoutCancel(ctx), publication.Draft); err != nil {
			return nil, fmt.Errorf("workflow published to %s, but removing draft failed: %w", publication.Path, err)
		}
		return &PersistResult{Path: publication.Path, Summary: publication.Summary}, nil
	}
}

// Plan checks that a session draft may become a workflow of the project, and
// writes nothing.
func (p *Persister) Plan(ctx context.Context, req PersistRequest) (*Publication, error) {
	if p == nil || p.SessionStore == nil {
		return nil, fmt.Errorf("persist not configured")
	}
	sessionID := strings.TrimSpace(req.SessionID)
	workflowID := strings.TrimSpace(req.WorkflowID)
	version := strings.TrimSpace(req.Version)
	if sessionID == "" {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "session_id", Code: "session_id_required", Message: "session_id required",
		}}}
	}
	if workflowID == "" {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "workflow_id", Code: "workflow_id_required", Message: "workflow_id required",
		}}}
	}
	if version == "" {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "version", Code: "version_required", Message: "version required",
		}}}
	}
	if !persistIDPattern.MatchString(workflowID) {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "workflow_id",
			Code:    "invalid_workflow_id",
			Message: fmt.Sprintf("workflow id %q must match ^[a-z][a-z0-9-]{1,48}$", workflowID),
		}}}
	}
	projectDir := strings.TrimSpace(req.ProjectDir)
	if projectDir == "" {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "project_dir", Code: "project_dir_required", Message: "session project_dir required",
		}}}
	}
	rec, err := p.SessionStore.Get(ctx, sessionID, workflowID, version)
	if err != nil {
		return nil, err
	}
	// Approval is asked only about a draft that exists.
	if err := p.checkApproval(req); err != nil {
		return nil, err
	}
	source := rec.ManifestYAML
	if rec.AuthoredYAML != "" {
		source = rec.AuthoredYAML
	}
	raw, err := workflowdef.ParseManifestYAML([]byte(source))
	if err != nil {
		if issues := workflowvalidation.PredicateLoadErrors(err, ""); len(issues) > 0 {
			return nil, &ComposeValidationFailed{Errors: issues}
		}
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "manifest", Code: "parse_error", Message: err.Error(),
		}}}
	}
	if raw.ID != workflowID {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "workflow_id",
			Code:    "id_mismatch",
			Message: fmt.Sprintf("url workflow_id %q does not match manifest id %q", workflowID, raw.ID),
		}}}
	}
	if raw.Version != version {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "version",
			Code:    "version_mismatch",
			Message: fmt.Sprintf("request version %q does not match session manifest version %q", version, raw.Version),
		}}}
	}
	triggerOverride := strings.TrimSpace(req.Trigger)
	featureDir, err := ResolvePersistFeatureDir(workflowID)
	if err != nil {
		return nil, &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "workflow_id", Code: "invalid_workflow_id", Message: err.Error(),
		}}}
	}
	effective, errs := p.validateForProject(req, raw)
	if len(errs) > 0 {
		return nil, &ComposeValidationFailed{Errors: errs}
	}
	// Preserve the manifest trigger when omitted; empty triggers are undiscoverable.
	if triggerOverride != "" {
		effective.Trigger = triggerOverride
	}
	yamlOut, err := projectManifestYAML(rec.AuthoredYAML, triggerOverride, effective)
	if err != nil {
		return nil, err
	}
	path := ProjectWorkflowOverlayPath(featureDir)
	dir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", featureDir)
	summary := effective.Summary()
	summary.Scope = api.WorkflowScopeProject
	publication := &Publication{
		ProjectDir: projectDir, Dir: dir, Path: path, YAML: yamlOut, Draft: *rec, Summary: summary,
		Trigger: strings.TrimSpace(effective.Trigger),
	}
	if publication.Before, publication.Exists, err = readManifest(publication.target()); err != nil {
		return nil, err
	}
	if err := p.checkPublication(publication); err != nil {
		return nil, err
	}
	return publication, nil
}

// checkPublication checks the prepared file against the project's other workflows.
func (p *Persister) checkPublication(pub *Publication) error {
	if pub.Trigger != "" {
		key := workflowdef.ManifestKey(pub.Draft.WorkflowID, pub.Draft.Version)
		if collision := p.checkTriggerCollision(pub.ProjectDir, key, filepath.Base(pub.Dir), pub.Trigger); collision != nil {
			return collision
		}
	}
	issues, err := workflowcatalog.ValidatePublication(pub.ProjectDir, pub.Path, []byte(pub.YAML))
	if err != nil {
		return err
	}
	if len(issues) > 0 {
		return &ComposeValidationFailed{Errors: issues}
	}
	return nil
}

// ErrManifestMoved reports that the workflow file is no longer the one the
// publication was prepared over.
var ErrManifestMoved = errors.New("the project workflow changed after it was read")

type projectPublishLock struct {
	ch   chan struct{}
	refs int
}

var (
	projectPublishLocksMu sync.Mutex
	projectPublishLocks   = map[string]*projectPublishLock{}
)

func projectLockKey(projectDir string) string {
	key := filepath.Clean(projectDir)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	return key
}

// lockProjectPublish serializes workflow publication commits within one project
// so concurrent publications cannot both pass trigger or catalog checks.
func lockProjectPublish(ctx context.Context, projectDir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := projectLockKey(projectDir)
	projectPublishLocksMu.Lock()
	entry := projectPublishLocks[key]
	if entry == nil {
		ch := make(chan struct{}, 1)
		ch <- struct{}{}
		entry = &projectPublishLock{ch: ch}
		projectPublishLocks[key] = entry
	}
	entry.refs++
	projectPublishLocksMu.Unlock()

	releaseRef := func() {
		projectPublishLocksMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(projectPublishLocks, key)
		}
		projectPublishLocksMu.Unlock()
	}

	select {
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	case <-entry.ch:
		return func() {
			entry.ch <- struct{}{}
			releaseRef()
		}, nil
	}
}

// Publish puts a prepared workflow into the project.
func (p *Persister) Publish(ctx context.Context, pub Publication) error {
	release, err := HoldProjects(ctx, pub.ProjectDir)
	if err != nil {
		return err
	}
	defer release()
	if err := p.Check(ctx, pub); err != nil {
		return err
	}
	return pub.Write(ctx)
}

// HoldProjects keeps every other publication out of the projects until release
// is called. What Check found then stays true of the app's own publications.
func HoldProjects(ctx context.Context, projectDirs ...string) (release func(), err error) {
	keys := make([]string, len(projectDirs))
	for i, dir := range projectDirs {
		keys[i] = projectLockKey(dir)
	}
	// One order for everyone, so two callers cannot wait for each other.
	slices.Sort(keys)
	var held []func()
	release = func() {
		for _, unlock := range held {
			unlock()
		}
	}
	for _, key := range slices.Compact(keys) {
		unlock, err := lockProjectPublish(ctx, key)
		if err != nil {
			release()
			return nil, err
		}
		held = append(held, unlock)
	}
	return release, nil
}

// Check reports what keeps a prepared workflow from being published now.
func (p *Persister) Check(ctx context.Context, pub Publication) error {
	if err := pub.Unmoved(ctx); err != nil {
		return err
	}
	return p.checkPublication(&pub)
}

// Write puts a checked workflow into the project that its caller holds, over the
// file it was prepared for and no other. Writing it twice changes nothing.
func (p Publication) Write(ctx context.Context) error {
	if err := p.Unmoved(ctx); err != nil {
		return err
	}
	return replaceManifest(p.target(), []byte(p.YAML), func(fseffect.Target, fseffect.Result) error { return p.Unmoved(ctx) })
}

// Unmoved fails with ErrManifestMoved unless the project still holds the file
// that the publication was prepared over, or already the published one.
func (p Publication) Unmoved(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, exists, err := readManifest(p.target())
	if err != nil {
		return err
	}
	published := exists && bytes.Equal(current, []byte(p.YAML))
	if !published && (exists != p.Exists || !bytes.Equal(current, p.Before)) {
		return ErrManifestMoved
	}
	return nil
}

// Beside refuses a publication that cannot be in the project together with
// others that are prepared with it: one file holds one workflow, and one
// trigger starts one.
func (p Publication) Beside(others []Publication) error {
	for _, other := range others {
		switch {
		case other.File() == p.File():
			return &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
				Field: "workflow_id", Code: "workflow_file_taken",
				Message: fmt.Sprintf("workflow %q is saved twice at once; the project keeps one version of it", p.Draft.WorkflowID),
			}}}
		case p.Trigger != "" && other.Trigger == p.Trigger:
			return &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
				Field: "trigger", Code: "trigger_collision",
				Message: fmt.Sprintf("trigger %q already declared by %s", p.Trigger, workflowdef.ManifestKey(other.Draft.WorkflowID, other.Draft.Version)),
			}}}
		}
	}
	return nil
}

func replaceManifest(target fseffect.Location, content []byte, unmoved func(fseffect.Target, fseffect.Result) error) error {
	if err := os.MkdirAll(target.Root, 0o750); err != nil {
		return err
	}
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: target, Source: bytes.NewReader(content),
		Mode: 0o600, DirMode: 0o750, BeforeCommit: unmoved,
	})
	return err
}

func readManifest(target fseffect.Location) ([]byte, bool, error) {
	file, err := fseffect.OpenRead(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(file)
	return raw, true, err
}

func (p *Persister) checkApproval(req PersistRequest) error {
	if !req.Confirm {
		return &PersistNotConfirmedError{}
	}
	return nil
}

func (p *Persister) validateForProject(req PersistRequest, raw workflowdef.Manifest) (workflowdef.Manifest, []api.ComposeValidationError) {
	if p.Registry == nil {
		return workflowdef.Manifest{}, []api.ComposeValidationError{{
			Field: "manifest", Code: "registry_unconfigured", Message: "condition registry required",
		}}
	}
	parentCatalog, err := p.parentCatalog(req.ProjectDir)
	if err != nil {
		return workflowdef.Manifest{}, []api.ComposeValidationError{{
			Field: "manifest", Code: "catalog_error", Message: err.Error(),
		}}
	}
	extendsRef := strings.TrimSpace(raw.Extends)
	effective, err := workflowdef.ResolveManifestChain(raw, parentCatalog)
	if err != nil {
		return workflowdef.Manifest{}, workflowvalidation.ExtendsChainErrors(err)
	}
	effective = workflowdef.FinalizeManifest(effective)
	var errs []api.ComposeValidationError
	errs = append(errs, p.validateAgents(effective.AllowedAgents)...)
	errs = append(errs, p.validateRulesPaths(req.ProjectDir, effective.Rules)...)
	errs = append(errs, workflowvalidation.ValidateComposeManifest(p.Registry, p.Obligations, effective)...)
	if p.Policy != nil {
		errs = append(errs, p.Policy.Apply(ComposePolicyInput{
			Raw:            raw,
			Effective:      effective,
			ExtendsRef:     extendsRef,
			SessionPosture: req.SessionPosture,
			PersistTier:    true,
		})...)
	}
	return effective, errs
}

func (p *Persister) parentCatalog(projectDir string) (map[string]workflowdef.Manifest, error) {
	return (&Composer{}).parentCatalog(projectDir)
}

func (p *Persister) validateAgents(allowed []string) []api.ComposeValidationError {
	c := &Composer{Agents: p.Agents}
	return c.validateAgents(allowed)
}

func (p *Persister) validateRulesPaths(projectDir string, rules []string) []api.ComposeValidationError {
	c := &Composer{ModuleRoot: p.ModuleRoot}
	return c.validateRulesPaths(projectDir, rules)
}

func (p *Persister) checkTriggerCollision(projectDir, excludeKey, excludeFeatureDir, trigger string) *ComposeValidationFailed {
	trigger = strings.TrimSpace(trigger)
	if trigger == "" {
		return nil
	}
	bindings, err := p.collectTriggers(projectDir, excludeFeatureDir)
	if err != nil {
		return &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field: "trigger", Code: "trigger_scan_error", Message: err.Error(),
		}}}
	}
	if workflowKey, ok := bindings[trigger]; ok && workflowKey != excludeKey {
		return &ComposeValidationFailed{Errors: []api.ComposeValidationError{{
			Field:   "trigger",
			Code:    "trigger_collision",
			Message: fmt.Sprintf("trigger %q already declared by %s", trigger, workflowKey),
		}}}
	}
	return nil
}

func (p *Persister) collectTriggers(projectDir, excludeFeatureDir string) (map[string]string, error) {
	out := map[string]string{}
	bundledRaw, _, err := workflowdef.LoadPackManifestsForCatalog(nil)
	if err != nil {
		return nil, err
	}
	for k, m := range bundledRaw {
		if tr := strings.TrimSpace(m.Trigger); tr != "" {
			out[tr] = k
		}
	}
	if strings.TrimSpace(projectDir) != "" {
		overlayDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows")
		if info, statErr := os.Stat(overlayDir); statErr == nil && info.IsDir() {
			overlayRaw, err := workflowdef.LoadManifestsRaw(overlayDir, excludeFeatureDir)
			if err != nil {
				return nil, err
			}
			for k, m := range overlayRaw {
				if tr := strings.TrimSpace(m.Trigger); tr != "" {
					out[tr] = k
				}
			}
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return nil, statErr
		}
	}
	return out, nil
}
