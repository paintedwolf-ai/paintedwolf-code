package settings

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ErrProjectSettingsNeedRepair refuses a write over project settings content
// the host did not apply: saving would replace what the person wrote.
var ErrProjectSettingsNeedRepair = errors.New("project settings file has content that was not applied; fix it before saving")

// Shared overlay rejection codes: a file none of which applied, and keys a
// project cannot hold that were ignored while the rest applied.
const (
	ProjectSettingsUnreadable      = "project_unreadable"
	ProjectSettingsFieldsForbidden = "project_fields_forbidden"
)

// ProjectRejection is project settings content the host did not apply.
type ProjectRejection struct {
	Code   string
	Detail string
}

// readProjectFile loads one project settings file. A missing file is absent;
// a file that cannot be read or decoded is rejected, never silently skipped.
func readProjectFile[T any](projectDir, basename string, load func(path string) (T, error)) (T, bool, *ProjectRejection) {
	value, err := load(settingsoverlay.ProjectOverlayPath(projectDir, basename))
	switch {
	case err == nil:
		return value, true, nil
	case errors.Is(err, fs.ErrNotExist):
		var zero T
		return zero, false, nil
	default:
		var zero T
		return zero, false, &ProjectRejection{Code: ProjectSettingsUnreadable, Detail: fmt.Sprintf("%s: %v", settingsoverlay.Rel(basename), err)}
	}
}

// decodeProjectFile decodes strictly, so a misspelled key is refused rather
// than ignored. An empty file sets nothing.
func decodeProjectFile[T any](data []byte, target *T) error {
	if err := config.DecodeYAML(data, target); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func rejections(r *ProjectRejection) []ProjectRejection {
	if r == nil {
		return nil
	}
	return []ProjectRejection{*r}
}

// projectLimitRule is one spend limit a project overlay may hold. Both the
// settings patch and a hand-written limits.yaml pass through these rules.
type projectLimitRule struct {
	fields []projectLimitField
	keys   []string // limits.yaml keys
	apply  func(overlay *SessionLimits, request, global SessionLimits)
	// looser reports that a patched field the overlay would not hold is
	// refused for loosening global; otherwise it needs an armed project
	// ceiling.
	looser func(request, global SessionLimits) bool
}

// projectLimitField is a settings patch field and its value as it takes effect.
// A patch whose value the stored overlay would not reproduce is refused, never
// dropped.
type projectLimitField struct {
	name string
	held func(lim SessionLimits) any
}

// projectLimitRules are the only limits a project overlay holds. Every other
// limit is a device setting.
var projectLimitRules = []projectLimitRule{
	{
		fields: []projectLimitField{
			{"spend_ceiling_enabled", func(lim SessionLimits) any { return lim.SpendCeilingEnabled }},
			{"session_spend_ceiling_nano_usd", func(lim SessionLimits) any { return ceilingNano(lim) }},
		},
		keys: []string{"spend_ceiling_enabled", "session_spend_ceiling_usd"},
		apply: func(overlay *SessionLimits, request, global SessionLimits) {
			if armedCeilingNano(global) == 0 || armedCeilingNano(request) < armedCeilingNano(global) {
				overlay.SessionSpendCeilingUSD = request.SessionSpendCeilingUSD
				overlay.SpendCeilingEnabled = true
			}
		},
		looser: func(_, global SessionLimits) bool { return armedCeilingNano(global) > 0 },
	},
	{
		fields: []projectLimitField{
			{"spend_warning_ratio", func(lim SessionLimits) any { return lim.SpendWarningRatio }},
		},
		keys: []string{"spend_warning_ratio"},
		apply: func(overlay *SessionLimits, request, global SessionLimits) {
			if request.SpendWarningRatio >= 0.1 && request.SpendWarningRatio <= 0.95 &&
				request.SpendWarningRatio != global.SpendWarningRatio {
				overlay.SpendWarningRatio = request.SpendWarningRatio
			}
		},
		looser: func(SessionLimits, SessionLimits) bool { return false },
	},
	{
		fields: []projectLimitField{
			{"spend_soft_stop", func(lim SessionLimits) any { return lim.SpendSoftStopEnabled() }},
		},
		keys: []string{"spend_soft_stop"},
		apply: func(overlay *SessionLimits, request, global SessionLimits) {
			if !request.SpendSoftStopEnabled() && global.SpendSoftStopEnabled() {
				off := false
				overlay.SpendSoftStop = &off
			}
		},
		looser: func(request, global SessionLimits) bool {
			return request.SpendSoftStopEnabled() && !global.SpendSoftStopEnabled()
		},
	},
}

// armedCeilingNano is the spend ceiling in force, or 0 when none is armed.
// Comparing in nano-USD keeps a ceiling read back from the API equal to itself.
func armedCeilingNano(lim SessionLimits) int64 {
	if !lim.SpendCeilingEnabled {
		return 0
	}
	return ceilingNano(lim)
}

func ceilingNano(lim SessionLimits) int64 {
	if lim.SessionSpendCeilingUSD <= 0 {
		return 0
	}
	nano, _ := cost.USDToNano(lim.SessionSpendCeilingUSD)
	return nano
}

// ProjectSpendRefusal names a project limits patch the overlay cannot keep.
type ProjectSpendRefusal struct {
	// Looser: the patch would loosen global; otherwise the field needs an
	// armed project ceiling.
	Looser bool
	Field  string
}

// Code is the API error the refusal answers with.
func (r *ProjectSpendRefusal) Code() wire.ApiErrorCode {
	if r.Looser {
		return wire.ApiErrorCodeProjectSpendLooser
	}
	return wire.ApiErrorCodeProjectSpendCeilingRequired
}

// ProjectSpendOverlay is what a project patch stores: the request's spend
// guardrail where it tightens global. patched names the fields the patch set;
// one whose requested value the overlay would not hold is refused.
func ProjectSpendOverlay(request, global SessionLimits, patched []string) (SessionLimits, *ProjectSpendRefusal) {
	overlay := SessionLimits{}
	if armedCeilingNano(request) > 0 {
		for _, rule := range projectLimitRules {
			rule.apply(&overlay, request, global)
		}
	}
	effective := MergeSessionLimits(global, overlay)
	for _, rule := range projectLimitRules {
		for _, field := range rule.fields {
			if slices.Contains(patched, field.name) && field.held(request) != field.held(effective) {
				return SessionLimits{}, &ProjectSpendRefusal{Looser: rule.looser(request, global), Field: field.name}
			}
		}
	}
	return overlay, nil
}

// DeviceOnlyLimitFields returns, sorted, the settings patch fields a project
// overlay cannot hold.
func DeviceOnlyLimitFields(fields []string) []string {
	var deviceOnly []string
	for _, field := range fields {
		if !slices.ContainsFunc(projectLimitRules, func(rule projectLimitRule) bool {
			return slices.ContainsFunc(rule.fields, func(f projectLimitField) bool { return f.name == field })
		}) {
			deviceOnly = append(deviceOnly, field)
		}
	}
	slices.Sort(deviceOnly)
	return deviceOnly
}

// projectLimitsFile is a project limits.yaml as the host applies it: only the
// limits projectLimitRules declare, with any device-only keys set aside.
type projectLimitsFile struct {
	layer   SessionLimits
	ignored []string
}

func loadProjectLimitsFile(path string) (projectLimitsFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return projectLimitsFile{}, err
	}
	var lim SessionLimits
	if err := decodeProjectFile(data, &lim); err != nil {
		return projectLimitsFile{}, err
	}
	file := projectLimitsFile{layer: projectLayer(lim)}
	src := reflect.ValueOf(lim)
	for i := range src.NumField() {
		if key := yamlKey(src.Type().Field(i)); !projectKey(key) && !src.Field(i).IsZero() {
			file.ignored = append(file.ignored, key)
		}
	}
	slices.Sort(file.ignored)
	return file, nil
}

// projectLayer keeps only the limits projectLimitRules let a project hold.
func projectLayer(lim SessionLimits) SessionLimits {
	var layer SessionLimits
	src, dst := reflect.ValueOf(lim), reflect.ValueOf(&layer).Elem()
	for i := range src.NumField() {
		if projectKey(yamlKey(src.Type().Field(i))) {
			dst.Field(i).Set(src.Field(i))
		}
	}
	return layer
}

func yamlKey(field reflect.StructField) string {
	key, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
	return key
}

func projectKey(key string) bool {
	return slices.ContainsFunc(projectLimitRules, func(rule projectLimitRule) bool {
		return slices.Contains(rule.keys, key)
	})
}

// rejection reports device-only keys the host ignored; the file's spend
// guardrail still applies.
func (f projectLimitsFile) rejection() *ProjectRejection {
	if len(f.ignored) == 0 {
		return nil
	}
	return &ProjectRejection{
		Code: ProjectSettingsFieldsForbidden,
		Detail: fmt.Sprintf("%s: %s are device settings and do not apply to a project",
			settingsoverlay.Rel(settingsoverlay.BasenameLimits), strings.Join(f.ignored, ", ")),
	}
}
