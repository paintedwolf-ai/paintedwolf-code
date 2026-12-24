package detectionpack

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

// RejectedRow is one refused project overlay row.
type RejectedRow struct {
	ID     string
	Code   api.DetectionPackRejectCode
	Detail string
}

// The project tier may only enable installed packs. A clone arrives with its
// overlay already in the tree, so disabling from there would let unreviewed
// content decide which rules never fire; enabling only adds asks.
//
// projectRowFields are the only keys a project row may carry.
var projectRowFields = map[string]bool{"id": true, "enabled": true}

// ProjectPacksRelPath is relative to the project root.
func ProjectPacksRelPath() string { return settingsoverlay.Rel("detection-packs.yaml") }

// ProjectPacksPath returns {projectDir}/<overlay>/detection-packs.yaml.
func ProjectPacksPath(projectDir string) string {
	return filepath.Join(projectDir, ProjectPacksRelPath())
}

// projectPackRow is one accepted row: a pack this project asks for. There is no
// enabled field because there is only one answer a project may give.
type projectPackRow struct {
	id string
}

// loadProjectPackRows reads the project overlay. Missing files are empty.
func loadProjectPackRows(projectDir string) ([]projectPackRow, []RejectedRow) {
	path := ProjectPacksPath(projectDir)
	data, err := os.ReadFile(path) // #nosec G304 -- project overlay under the caller's project dir
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		// The path error would carry the absolute path to the person's screen.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, []RejectedRow{{
			Code:   api.DetectionPackRejectProjectUnreadable,
			Detail: fmt.Sprintf("could not read %s: %v", ProjectPacksRelPath(), err),
		}}
	}
	// Rows decode loosely so an unknown key refuses that row rather than the file.
	var raw struct {
		Packs []map[string]any `yaml:"packs"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, []RejectedRow{{
			Code:   api.DetectionPackRejectProjectUnreadable,
			Detail: fmt.Sprintf("could not parse %s: %v", ProjectPacksRelPath(), err),
		}}
	}

	var rows []projectPackRow
	var rejected []RejectedRow
	seen := map[string]struct{}{}
	for _, entry := range raw.Packs {
		id := ""
		if v, ok := entry["id"]; ok && v != nil {
			id = strings.TrimSpace(fmt.Sprint(v))
		}
		var extra []string
		for key := range entry {
			if !projectRowFields[strings.TrimSpace(key)] {
				extra = append(extra, key)
			}
		}
		switch {
		case len(extra) > 0:
			sort.Strings(extra)
			rejected = append(rejected, RejectedRow{
				ID:   id,
				Code: api.DetectionPackRejectProjectFieldsForbidden,
				Detail: "a project row may only set id and enabled; saw " +
					strings.Join(extra, ", "),
			})
		case id == "":
			rejected = append(rejected, RejectedRow{Code: api.DetectionPackRejectInvalidEntry, Detail: "row is missing id"})
		default:
			if _, dup := seen[id]; dup {
				rejected = append(rejected, RejectedRow{ID: id, Code: api.DetectionPackRejectDuplicateID, Detail: "id appears more than once"})
				continue
			}
			seen[id] = struct{}{}
			enabled, ok := entry["enabled"].(bool)
			if !ok {
				rejected = append(rejected, RejectedRow{
					ID:     id,
					Code:   api.DetectionPackRejectInvalidEntry,
					Detail: "enabled must be true",
				})
				continue
			}
			if !enabled {
				rejected = append(rejected, RejectedRow{
					ID:   id,
					Code: api.DetectionPackRejectInvalidEntry,
					Detail: "a project may only turn a pack on; turning one off is a " +
						"device decision, made in Settings",
				})
				continue
			}
			rows = append(rows, projectPackRow{id: id})
		}
	}
	return rows, rejected
}

// ForProject returns the catalog as it holds for the project at projectDir: the
// device's packs, with those on that the project asks for. An empty directory
// is the device's own catalog.
func (c *Catalog) ForProject(projectDir string) *Catalog {
	if strings.TrimSpace(projectDir) == "" {
		return c
	}
	rows, rejected := loadProjectPackRows(projectDir)
	packs := slices.Clone(c.Packs)
	rejected = append(rejected, applyProjectEnableOverlay(packs, rows)...)
	return &Catalog{Packs: packs, Warnings: c.Warnings, Rejected: rejected}
}

// ProjectUnread says why the project's pack file could not be read, nil when it
// was. The device's packs still run; which ones the project adds is unknown.
func (c *Catalog) ProjectUnread() error {
	for _, row := range c.Rejected {
		if row.Code == api.DetectionPackRejectProjectUnreadable {
			return errors.New(row.Detail)
		}
	}
	return nil
}

// EnabledIDs returns the ids of the packs that are on, in catalog order.
func (c *Catalog) EnabledIDs() []string {
	var ids []string
	for _, pack := range c.Packs {
		if pack.Enabled {
			ids = append(ids, pack.ID)
		}
	}
	return ids
}

// applyProjectEnableOverlay turns on the packs the project names. An id the
// device does not have is refused rather than created, and no row can turn one
// off, so this tier only ever adds asks to what the device already hears.
func applyProjectEnableOverlay(packs []Pack, rows []projectPackRow) []RejectedRow {
	byID := make(map[string]int, len(packs))
	for i := range packs {
		byID[packs[i].ID] = i
	}
	var rejected []RejectedRow
	for _, row := range rows {
		idx, ok := byID[row.id]
		if !ok {
			rejected = append(rejected, RejectedRow{
				ID:     row.id,
				Code:   api.DetectionPackRejectProjectUnknownID,
				Detail: "no detection pack with this id is installed on this device",
			})
			continue
		}
		packs[idx].Enabled = true
	}
	return rejected
}
