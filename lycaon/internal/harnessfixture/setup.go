package harnessfixture

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

type Overlay struct {
	Script              *WorkerScript     `json:"script,omitempty" yaml:"script,omitempty"`
	Verify              string            `json:"verify,omitempty" yaml:"verify,omitempty"`
	VerificationVerdict string            `json:"verification_verdict,omitempty" yaml:"verification_verdict,omitempty"`
	ResultStatus        string            `json:"result_status,omitempty" yaml:"result_status,omitempty"`
	Label               string            `json:"label" yaml:"label"`
	Files               map[string]string `json:"files" yaml:"files"`
}

// WorkerPolicyScripted declares that every worker the coordinator can reach is
// fixture-driven: an unplanned dispatch settles as failed instead of reaching a model.
const WorkerPolicyScripted = "scripted"

type Setup struct {
	Policy           string            `json:"policy,omitempty" yaml:"policy,omitempty"`
	Overlays         []Overlay         `json:"overlays" yaml:"overlays"`
	Dispatches       []DispatchScript  `json:"dispatches,omitempty" yaml:"dispatches,omitempty"`
	IntegrationFiles map[string]string `json:"integration_files" yaml:"integration_files"`
}

// Scripted reports whether any prepared child or fresh dispatch is fixture-driven.
func (s Setup) Scripted() bool {
	if len(s.Dispatches) > 0 || s.Policy == WorkerPolicyScripted {
		return true
	}
	for _, overlay := range s.Overlays {
		if overlay.Script != nil {
			return true
		}
	}
	return false
}

type Request struct {
	SessionID string `json:"session_id"`
	Setup     Setup  `json:"setup"`
}

func (o Overlay) completionStatus() (api.CompletionLegStatus, error) {
	switch api.CompletionLegStatus(o.ResultStatus) {
	case "", api.CompletionLegStatusComplete:
		return api.CompletionLegStatusComplete, nil
	case api.CompletionLegStatusPartial:
		return api.CompletionLegStatusPartial, nil
	case api.CompletionLegStatusBlocked:
	}
	return "", fmt.Errorf("prepared worker result must be complete or partial")
}

func (s Setup) Validate() error {
	if s.Policy != "" && s.Policy != WorkerPolicyScripted {
		return fmt.Errorf("unknown worker policy %q", s.Policy)
	}
	if len(s.Overlays) > 4 || len(s.Dispatches) > 4 || (len(s.Overlays) == 0 && len(s.Dispatches) == 0 && s.Policy != WorkerPolicyScripted) {
		return fmt.Errorf("fixture requires one to four overlays or dispatches, or a scripted worker policy")
	}
	keys := map[string]bool{}
	for _, dispatch := range s.Dispatches {
		if err := dispatch.Validate(); err != nil {
			return err
		}
		if keys[dispatch.Key()] {
			return fmt.Errorf("dispatch scripts must declare distinct scopes")
		}
		keys[dispatch.Key()] = true
	}
	seen := map[string]bool{}
	for _, overlay := range s.Overlays {
		status, err := overlay.completionStatus()
		if err != nil {
			return err
		}
		if (overlay.Verify == "") != (overlay.VerificationVerdict == "") || (overlay.VerificationVerdict != "" && overlay.VerificationVerdict != api.SourceVerdictPassed && overlay.VerificationVerdict != api.SourceVerdictFailed) {
			return fmt.Errorf("prepared verification requires its command and passed or failed verdict")
		}
		if strings.TrimSpace(overlay.Label) == "" || seen[overlay.Label] || len(overlay.Files) == 0 {
			return fmt.Errorf("overlay requires a unique label and file changes")
		}
		if overlay.Script != nil {
			if status != api.CompletionLegStatusPartial {
				return fmt.Errorf("a worker script continues a partial return")
			}
			if err := overlay.Script.Validate(); err != nil {
				return err
			}
		}
		seen[overlay.Label] = true
		if err := validateFiles(overlay.Files); err != nil {
			return err
		}
	}
	return validateFiles(s.IntegrationFiles)
}

func validateFiles(files map[string]string) error {
	for name, body := range files {
		if !filepath.IsLocal(name) || filepath.ToSlash(filepath.Clean(name)) != name || len(body) > 65536 {
			return fmt.Errorf("fixture file must be a normalized relative path of at most 64 KiB: %q", name)
		}
		for _, part := range strings.Split(name, "/") {
			if strings.HasPrefix(part, ".") {
				return fmt.Errorf("fixture cannot change hidden paths: %q", name)
			}
		}
	}
	return nil
}
