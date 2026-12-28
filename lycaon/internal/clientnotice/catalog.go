// Package clientnotice loads bundled notice copy.
package clientnotice

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/pkg/api"
)

// Scope identifies notice placement.
type Scope string

const (
	ScopeApp     Scope = "app"
	ScopeProject Scope = "project"
	ScopeSession Scope = "session"
)

// Notice defines one generated client notice.
type Notice struct {
	Kind            string `yaml:"-"`
	Scope           Scope  `yaml:"scope"`
	Title           string `yaml:"title"`
	Message         string `yaml:"message"`
	SuggestedAction string `yaml:"suggested_action"`
	// Action identifies an in-app destination.
	Action string `yaml:"action"`
	// StartFailure marks the notice as the stop for the managed engine start
	// failure whose code equals Kind.
	StartFailure *StartFailure `yaml:"start_failure"`
	// Connectivity marks a lost engine connection, which the connection stop
	// screen presents instead of the notice rail.
	Connectivity bool `yaml:"connectivity"`
}

// StartFailureRecovery is the way out a start-failure stop offers.
type StartFailureRecovery string

const (
	RecoveryReconnect            StartFailureRecovery = "reconnect"
	RecoveryQuitDesktop          StartFailureRecovery = "quit_desktop"
	RecoveryResetCredentialVault StartFailureRecovery = "reset_credential_vault"
)

// StartFailureRecoveries returns the closed recovery vocabulary, in emission order.
func StartFailureRecoveries() []StartFailureRecovery {
	return []StartFailureRecovery{
		RecoveryReconnect,
		RecoveryQuitDesktop,
		RecoveryResetCredentialVault,
	}
}

// StartFailure declares how Den stops for one engine start failure. This type
// defines the start_failure schema; codegen-client-notices derives Den's
// SidecarStartFailure, StartFailureRecovery and START_FAILURES from it.
type StartFailure struct {
	Recovery StartFailureRecovery `yaml:"recovery"`
	// Resettable offers destructive vault reset beside the recovery.
	Resettable bool `yaml:"resettable"`
	// ShowDiagnostic shows the shell's start detail under the catalog copy.
	ShowDiagnostic bool `yaml:"show_diagnostic"`
}

// Catalog is every client notice, ordered by kind so codegen output is stable.
type Catalog struct {
	Notices []Notice
}

// Load reads every YAML in the bundled client-notices directory.
func Load() (*Catalog, error) {
	entries, err := config.List(config.ClientNoticesDir)
	if err != nil {
		return nil, fmt.Errorf("client notices dir: %w", err)
	}

	var notices []Notice
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		raw, err := config.Read(config.ClientNoticesDir.Join(name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		n, err := ParseNotice(strings.TrimSuffix(name, ".yaml"), raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		notices = append(notices, n)
	}
	if len(notices) == 0 {
		return nil, fmt.Errorf("no client notices found in %s", config.ClientNoticesDir)
	}
	sort.Slice(notices, func(i, j int) bool { return notices[i].Kind < notices[j].Kind })
	return &Catalog{Notices: notices}, nil
}

// ParseNotice decodes and validates a single client-notice YAML file.
func ParseNotice(kind string, raw []byte) (Notice, error) {
	var n Notice
	if err := config.DecodeYAML(raw, &n); err != nil {
		return Notice{}, fmt.Errorf("parse: %w", err)
	}
	n.Kind = kind
	if err := n.validate(); err != nil {
		return Notice{}, err
	}
	return n, nil
}

func (n Notice) validate() error {
	if strings.TrimSpace(n.Title) == "" {
		return fmt.Errorf("title is required")
	}
	if strings.TrimSpace(n.Message) == "" {
		return fmt.Errorf("message is required")
	}
	switch n.Scope {
	case ScopeApp, ScopeProject, ScopeSession:
	default:
		return fmt.Errorf("scope must be app, project, or session (got %q)", n.Scope)
	}
	if n.Action != "" && !slices.Contains(api.AllNoticeActionValues(), api.NoticeAction(n.Action)) {
		return fmt.Errorf("action must be one of %v (got %q)", api.AllNoticeActionValues(), n.Action)
	}
	if n.StartFailure != nil && !slices.Contains(StartFailureRecoveries(), n.StartFailure.Recovery) {
		return fmt.Errorf("start_failure.recovery must be one of %v (got %q)", StartFailureRecoveries(), n.StartFailure.Recovery)
	}
	return nil
}
