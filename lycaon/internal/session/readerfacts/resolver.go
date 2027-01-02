// Package readerfacts resolves the session host facts every prompt Reader for
// a session derives from.
package readerfacts

import (
	"context"

	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

// Sources are the session services host facts come from.
type Sources struct {
	Catalog     *sessioncatalog.Service
	Profiles    *profiles.Service
	Workspace   *sessionscope.Service
	Workspaces  *workerworkspace.Service
	ToolContext *toolcontext.Service
}

// Resolver derives prompts.HostFacts for a live session.
type Resolver struct {
	src            Sources
	PythonServices func() toolcontract.PythonServices
	// RecordServices names the bound services that apply record writes.
	RecordServices  func() []string
	webSearch       func() bool
	allowedAgentsFn func(ctx context.Context, sess *api.Session) ([]string, error)
}

// New returns a Resolver over src; Bind completes it.
func New(src Sources) *Resolver { return &Resolver{src: src} }

// Bind installs the web-search predicate the turn projection also applies and
// the source of the coordinator run's declared dispatch roster.
func (r *Resolver) Bind(webSearch func() bool, allowedAgents func(context.Context, *api.Session) ([]string, error)) {
	r.webSearch, r.allowedAgentsFn = webSearch, allowedAgents
}

// Observation is what the host observes about one session; Derive turns it
// into the facts a Reader reads.
type Observation struct {
	Session *api.Session
	// Catalog is the session's captured effective catalog view.
	Catalog *extpacks.EffectiveCatalog
	// Profiles are the session's catalog profiles constrained by its posture.
	Profiles []sandbox.ToolProfile
	Schemas  *toolschema.Config
	Roots    []projectroot.RootRef
	// BranchRoot is a worker's isolated checkout; OnWorkerBranch reports one.
	BranchRoot            string
	OnWorkerBranch        bool
	WebSearch             bool
	ApprovalPosture       gate.Posture
	PythonServices        toolcontract.PythonServices
	PythonSource          toolcontract.PythonSource
	CommandExternalHidden bool
	ClosedPersonalPlaces  []string
	RecordsUnreadable     bool
	ReviewAssignments     map[string]bool
	RecordsDatabase       string
	FolderDatabase        bool
	FolderDatabases       []string
	RecordServices        []string
	SessionScratchDir     string
	// AllowedAgents is the run's declared roster; nil uses the ambient roster.
	AllowedAgents []string
	// IsRepo reports whether a path is inside a Git repository.
	IsRepo func(path string) bool
}

// Derive computes host facts from one observation.
func Derive(obs Observation) (prompts.HostFacts, error) {
	sess := obs.Session
	if sess == nil {
		return prompts.HostFacts{}, errors.New("reader facts: no session")
	}
	if len(obs.Profiles) == 0 {
		return prompts.HostFacts{}, fmt.Errorf("reader facts: no catalog tool profiles for session %s", sess.ID)
	}
	if obs.IsRepo == nil {
		return prompts.HostFacts{}, errors.New("reader facts: no repository probe")
	}
	hasGit, hasAnyGit := gitFacts(obs.Roots, sess, obs.BranchRoot, obs.IsRepo)
	mode := string(api.SessionModeAgent)
	if sess.Mode == api.SessionModeAsk {
		mode = string(api.SessionModeAsk)
	}
	facts := prompts.HostFacts{
		Catalog:               obs.Catalog,
		SessionMode:           mode,
		Profiles:              obs.Profiles,
		Schemas:               obs.Schemas,
		RootCount:             len(obs.Roots),
		HasGit:                hasGit,
		HasAnyGitRoot:         hasAnyGit,
		OnWorkerBranch:        obs.OnWorkerBranch,
		WorkerLeg:             sess.IsWorkerChild(),
		PythonSession:         toolcontract.SessionPythonSource(sess, obs.PythonSource),
		WebSearch:             obs.WebSearch,
		ReviewsConfinedWrites: obs.ApprovalPosture.ReviewsConfinedWrites(),
		PythonServices:        obs.PythonServices,
		CommandExternalHidden: obs.CommandExternalHidden,
		ClosedPersonalPlaces:  obs.ClosedPersonalPlaces,
		RecordsUnreadable:     obs.RecordsUnreadable,
		ReviewAssignments:     obs.ReviewAssignments,
		RecordsDatabase:       obs.RecordsDatabase,
		FolderDatabase:        obs.FolderDatabase,
		FolderDatabases:       obs.FolderDatabases,
		RecordServices:        obs.RecordServices,
		SessionScratchDir:     strings.TrimSpace(obs.SessionScratchDir),
	}
	if !sess.IsWorkerChild() {
		facts.SpawnAllowlist = append([]string(nil), obs.AllowedAgents...)
		if len(facts.SpawnAllowlist) == 0 {
			facts.SpawnAllowlist = spawn.AmbientAllowedAgents()
		}
	}
	return facts, nil
}

// HostFacts resolves sess's host facts for a reader under profileID, or an error
// naming the fact that could not be established.
func (r *Resolver) HostFacts(ctx context.Context, sess *api.Session, profileID string) (prompts.HostFacts, error) {
	obs, err := r.Observe(ctx, sess, profileID)
	if err != nil {
		return prompts.HostFacts{}, err
	}
	return Derive(obs)
}

// Observe gathers sess's observation from the session services. The databases
// are those that profileID may open.
func (r *Resolver) Observe(ctx context.Context, sess *api.Session, profileID string) (Observation, error) {
	if r == nil || sess == nil {
		return Observation{}, errors.New("reader facts: no session")
	}
	if r.webSearch == nil {
		return Observation{}, errors.New("reader facts: web search state unbound")
	}
	src := r.src
	if src.Catalog == nil || src.Profiles == nil || src.Workspace == nil || src.Workspaces == nil || src.ToolContext == nil {
		return Observation{}, errors.New("reader facts: session sources incomplete")
	}
	// Without a session view, admission reads the shipped profiles; so does the Reader.
	var (
		catalog  *extpacks.EffectiveCatalog
		profiles []sandbox.ToolProfile
		schemas  *toolschema.Config
	)
	if view := src.Catalog.ViewForSession(ctx, sess); view != nil {
		catalog, profiles, schemas = view.Catalog, view.ToolProfiles, view.ToolSchemas
	}
	if len(profiles) == 0 {
		shipped, err := sandbox.LoadToolProfiles()
		if err != nil {
			return Observation{}, fmt.Errorf("reader facts: tool profiles: %w", err)
		}
		profiles = shipped
	}
	roots, err := src.Workspace.Roots(ctx, sess)
	if err != nil {
		return Observation{}, fmt.Errorf("reader facts: workspace roots: %w", err)
	}
	task, err := src.Workspaces.PromptJob(ctx, sess)
	if err != nil {
		return Observation{}, fmt.Errorf("reader facts: worker workspace: %w", err)
	}
	// Databases that cannot be read stop no turn: their folder rows say so, and
	// a query of them reports it.
	databases, frameErr := src.Workspace.DatabaseFrame(ctx, sess, profileID)
	unreadable := frameErr != nil && !errors.Is(frameErr, workspace.ErrUnavailable)
	if unreadable {
		slog.WarnContext(ctx, "session databases not read for the prompt", "session_id", sess.ID, "error", frameErr)
	}
	recordsDatabase, folderDatabase, folderDatabases := databases.RecordsOperand(), databases.ListsFolder(), databases.FolderOperands()
	if databases == nil && !unreadable && sess.IsWorkerChild() {
		// A round's instructions are written before it opens its databases.
		recordsDatabase, folderDatabase, folderDatabases = upcomingDatabases(roots)
	}
	branchRoot, source := workerworkspace.PromptSource(sess, task)
	topology, err := src.Workspaces.RecordTopology(ctx, sess)
	if err != nil {
		return Observation{}, fmt.Errorf("reader facts: %w", err)
	}
	obs := Observation{
		Session:               sess,
		Catalog:               catalog,
		Profiles:              src.Profiles.ConstrainSessionProfiles(ctx, sess, profiles),
		Schemas:               schemas,
		Roots:                 roots,
		BranchRoot:            branchRoot,
		OnWorkerBranch:        source.OnBranch,
		PythonSource:          source,
		WebSearch:             r.webSearch(),
		ApprovalPosture:       src.Profiles.ProjectApprovalPosture(ctx, sess),
		CommandExternalHidden: src.Profiles.CommandExternalHidden(),
		ClosedPersonalPlaces:  src.Profiles.ClosedPersonalPlaces(ctx, sess),
		RecordsUnreadable:     unreadable,
		ReviewAssignments:     topology.ReviewAssignments,
		RecordsDatabase:       recordsDatabase,
		FolderDatabase:        folderDatabase,
		FolderDatabases:       folderDatabases,
		IsRepo:                gitrepo.MayHold,
	}
	if r.PythonServices != nil {
		obs.PythonServices = r.PythonServices()
	}
	if r.RecordServices != nil {
		obs.RecordServices = r.RecordServices()
	}
	// A child the spawn has not created yet has no scratch folder.
	if !sess.IsWorkerChild() || strings.TrimSpace(sess.ID) != "" {
		obs.SessionScratchDir = src.ToolContext.ScratchDir(ctx, sess)
	}
	if !sess.IsWorkerChild() {
		if obs.AllowedAgents, err = r.allowedAgents(ctx, sess); err != nil {
			return Observation{}, err
		}
	}
	return obs, nil
}

// upcomingDatabases names the databases that a round over roots will open.
func upcomingDatabases(roots []projectroot.RootRef) (records string, folder bool, folders []string) {
	var inventory workspace.Inventory
	for _, root := range roots {
		inventory.Roots = append(inventory.Roots, workspace.Root{ID: root.ID, Label: root.Label, Variable: root.Variable})
	}
	return recordrelations.QuotedOperand(inventory.AvailableNamespace(), recordrelations.RecordsName), len(roots) > 0, workspace.UpcomingFolderOperands(inventory)
}

func (r *Resolver) allowedAgents(ctx context.Context, sess *api.Session) ([]string, error) {
	if sess.ID == "" {
		return spawn.AmbientAllowedAgents(), nil
	}
	if r.allowedAgentsFn == nil {
		return nil, errors.New("reader facts: allowed agents source unbound")
	}
	agents, err := r.allowedAgentsFn(ctx, sess)
	if err != nil {
		return nil, fmt.Errorf("reader facts: allowed agents: %w", err)
	}
	return agents, nil
}

// gitFacts reports whether the active root, or a worker's branch checkout,
// is a Git repository, and whether any root is.
func gitFacts(roots []projectroot.RootRef, sess *api.Session, branchRoot string, isRepo func(string) bool) (hasGit, hasAnyGit bool) {
	primary := ""
	if root, err := projectroot.ActiveRoot(roots, sess.WorkspaceRootID); err == nil {
		primary = root.Path
	} else if root, err := projectroot.PrimaryRoot(roots); err == nil {
		primary = root.Path
	}
	if strings.TrimSpace(primary) == "" {
		primary = sess.WorkspacePath
	}
	probe := func(path string) bool { return strings.TrimSpace(path) != "" && isRepo(strings.TrimSpace(path)) }
	hasGit = probe(primary) || probe(branchRoot)
	hasAnyGit = hasGit
	for _, root := range roots {
		if hasAnyGit {
			break
		}
		hasAnyGit = probe(root.Path)
	}
	return hasGit, hasAnyGit
}
