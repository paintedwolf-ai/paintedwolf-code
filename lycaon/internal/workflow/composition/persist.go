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
	// Review decides on the prepared file before anything is created. A person
	// who persists directly has already decided.
	Review func(ctx context.Context, file PersistFile) error
}

// PersistFile is the exact replacement a persist is about to publish.
type PersistFile struct {
	// Rel is relative to the project folder.
	Rel    string
	Before []byte
	// Exists tells an empty file from an absent one.
	Exists bool
	After  []byte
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

// Persist validates and atomically writes a session workflow to the project overlay.
func (p *Persister) Persist(ctx context.Context, req PersistRequest) (*PersistResult, error) {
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
	validatePublication := func() error {
		if trigger := strings.TrimSpace(effective.Trigger); trigger != "" {
			if collision := p.checkTriggerCollision(projectDir, workflowdef.ManifestKey(workflowID, version), featureDir, trigger); collision != nil {
				return collision
			}
		}
		issues, vErr := workflowcatalog.ValidatePublication(projectDir, path, []byte(yamlOut))
		if vErr != nil {
			return vErr
		}
		if len(issues) > 0 {
			return &ComposeValidationFailed{Errors: issues}
		}
		return nil
	}
	target := fseffect.Location{
		Root: filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", featureDir),
		Rel:  config.WorkflowManifestName,
	}
	if err := publishManifest(ctx, projectDir, target, PersistFile{Rel: path, After: []byte(yamlOut)}, req.Review, validatePublication); err != nil {
		return nil, err
	}
	if err := p.SessionStore.DeletePublished(context.WithoutCancel(ctx), *rec); err != nil {
		return nil, fmt.Errorf("workflow published to %s, but removing draft failed: %w", path, err)
	}
	summary := effective.Summary()
	summary.Scope = api.WorkflowScopeProject
	return &PersistResult{
		Path:    path,
		Summary: summary,
	}, nil
}

var errManifestMoved = errors.New("the project workflow changed during its review")

type projectPublishLock struct {
	ch   chan struct{}
	refs int
}

var (
	projectPublishLocksMu sync.Mutex
	projectPublishLocks   = map[string]*projectPublishLock{}
)

// lockProjectPublish serializes workflow publication commits within one project
// so concurrent publications cannot both pass trigger or catalog checks.
func lockProjectPublish(ctx context.Context, projectDir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := filepath.Clean(projectDir)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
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

// publishManifest replaces target with file.After once review admits it over the
// current file. Trigger and project-catalog checks run before each review and
// again under the project's publication lock right before replacement. A file
// that moves while a person decides is reviewed again.
func publishManifest(
	ctx context.Context,
	projectDir string,
	target fseffect.Location,
	file PersistFile,
	review func(context.Context, PersistFile) error,
	validate func() error,
) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if review != nil {
			if validate != nil {
				if err := validate(); err != nil {
					return err
				}
			}
			var err error
			if file.Before, file.Exists, err = readManifest(target); err != nil {
				return err
			}
			if err := review(ctx, file); err != nil {
				return err
			}
		}
		err := func() error {
			unlock, err := lockProjectPublish(ctx, projectDir)
			if err != nil {
				return err
			}
			defer unlock()
			checkReady := func() error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if review != nil {
					current, exists, err := readManifest(target)
					if err != nil {
						return err
					}
					if exists != file.Exists || !bytes.Equal(current, file.Before) {
						return errManifestMoved
					}
				}
				if validate != nil {
					return validate()
				}
				return nil
			}
			if err := checkReady(); err != nil {
				return err
			}
			return replaceManifest(target, file.After, func(fseffect.Target, fseffect.Result) error {
				return checkReady()
			})
		}()
		if !errors.Is(err, errManifestMoved) {
			return err
		}
	}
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
		entries, readErr := os.ReadDir(overlayDir)
		if readErr == nil {
			for _, ent := range entries {
				if !ent.IsDir() || strings.HasPrefix(ent.Name(), "_") || ent.Name() == excludeFeatureDir {
					continue
				}
				manifestPath := filepath.Join(overlayDir, ent.Name(), config.WorkflowManifestName)
				if _, statErr := os.Stat(manifestPath); statErr != nil {
					if os.IsNotExist(statErr) {
						continue
					}
					return nil, statErr
				}
				m, loadErr := workflowdef.LoadManifestFromFile(manifestPath)
				if loadErr != nil {
					return nil, loadErr
				}
				if tr := strings.TrimSpace(m.Trigger); tr != "" {
					out[tr] = workflowdef.ManifestKey(m.ID, m.Version)
				}
			}
		} else if !os.IsNotExist(readErr) {
			return nil, readErr
		}
	}
	return out, nil
}
