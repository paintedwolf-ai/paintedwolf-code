package detectionpack

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
		// A path error would carry the absolute path to the person's screen.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, []RejectedRow{{
			Code:   api.DetectionPackRejectProjectUnreadable,
			Detail: fmt.Sprintf("could not read %s: %v", ProjectPacksRelPath(), err),
		}}
	}
	// Rows decode loosely, so an unknown key in one refuses that row. An unknown
	// key beside packs leaves open what the file asks for and refuses the file.
	var raw struct {
		Packs []map[string]any `yaml:"packs"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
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

// ProjectFault says that a project's own choice of packs is unknown, and which
// packs run there only because of that.
type ProjectFault struct {
	Detail string
	packs  map[string]bool
}

// Of returns the fault when it is the only reason a pack runs, "" otherwise.
func (f *ProjectFault) Of(packID string) string {
	if f == nil || !f.packs[packID] {
		return ""
	}
	return f.Detail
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
	project := &Catalog{Packs: packs, Warnings: c.Warnings, Rejected: rejected}
	for _, row := range rejected {
		if row.Code == api.DetectionPackRejectProjectUnreadable {
			return project.WithUnknownChoice(row.Detail)
		}
		if row.ID == "" {
			return project.WithUnknownChoice(fmt.Sprintf("could not tell which pack an entry of %s names: %s", ProjectPacksRelPath(), row.Detail))
		}
	}
	return project
}

// WithUnknownChoice returns the catalog of a project whose choice of packs is
// unknown. The choice can only add packs of this device, so all of them run.
func (c *Catalog) WithUnknownChoice(detail string) *Catalog {
	packs := slices.Clone(c.Packs)
	fault := &ProjectFault{Detail: detail, packs: map[string]bool{}}
	for i := range packs {
		if !packs[i].Enabled {
			packs[i].Enabled = true
			fault.packs[packs[i].ID] = true
		}
	}
	return &Catalog{Packs: packs, Warnings: c.Warnings, Rejected: c.Rejected, Fault: fault}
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
