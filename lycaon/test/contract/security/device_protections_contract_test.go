package contract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/securityoverlay"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// deviceProtection is one list a person can extend: a file that adds an entry,
// the same file with an entry the host refuses, and whether the entry applies.
type deviceProtection struct {
	file, usable, refused string
	refusedLine           string
	applies               func(*testing.T, *securityoverlay.DeviceFiles) bool
}

func deviceProtections() map[securityoverlay.DeviceList]deviceProtection {
	return map[securityoverlay.DeviceList]deviceProtection{
		securityoverlay.SensitiveLocations: {
			file:        string(securityoverlay.SensitiveLocations) + "/own.yaml",
			usable:      "version: 1\nlocations:\n  - id: own\n    title: Own\n    mode: any\n    paths: [/own/place]\n",
			refused:     "version: 1\nlocations:\n  - id: own\n    title: Own\n    mode: any\n    paths: [/own/place]\n  - id: other\n    title: Other\n    mode: sideways\n    paths: [/other]\n",
			refusedLine: "line 7:",
			applies: func(t *testing.T, files *securityoverlay.DeviceFiles) bool {
				catalog, err := sensitivepath.LoadForDevice(files)
				testutil.FailErr(t, "load sensitive locations", err)
				_, found := catalog.Match("/own/place", sensitivepath.ModeRead)
				return found
			},
		},
		securityoverlay.HighRiskDestinations: {
			file:        string(securityoverlay.HighRiskDestinations),
			usable:      "consequence_band_paths:\n  own:\n    - /own/place\n",
			refused:     "consequence_band_paths:\n  own:\n    - /own/place\n  other: 5\n",
			refusedLine: "line 4:",
			applies: func(t *testing.T, files *securityoverlay.DeviceFiles) bool {
				paths, err := approvals.LoadMergedConsequenceBandPaths(files)
				testutil.FailErr(t, "load high-risk destinations", err)
				return paths.Intersects("/own/place")
			},
		},
		securityoverlay.ActionSemantics: {
			file:        string(securityoverlay.ActionSemantics),
			usable:      ownMapping,
			refused:     ownMapping + "  - id: other\n",
			refusedLine: "line 8:",
			applies: func(t *testing.T, files *securityoverlay.DeviceFiles) bool {
				catalog, err := detectionpack.LoadActionSemantics(files)
				testutil.FailErr(t, "load action semantics", err)
				return strings.Contains(strings.Join(catalog.MappingIDs(), "\n"), "own-mapping")
			},
		},
	}
}

const ownMapping = `version: 1
mappings:
  - id: own-mapping
    description: Own mapping.
    references: [https://example.test/api]
    approval_subject_re: '^own$'
    action_effects: [delete]
`

// Whatever stops the host from using a person's protection list, the
// protections it last read stay in force and the person is told which file and
// line to fix. Only deleting the file ends them.
func TestDeviceProtectionsOutliveAnUnusableFile(t *testing.T) {
	fixtures := deviceProtections()
	for _, list := range []securityoverlay.DeviceList{
		securityoverlay.SensitiveLocations,
		securityoverlay.HighRiskDestinations,
		securityoverlay.ActionSemantics,
	} {
		fixture, ok := fixtures[list]
		if !ok {
			t.Errorf("%s: no fixture says how its protections apply", list)
			continue
		}
		breakages := map[string]struct {
			line  string
			apply func(t *testing.T, path string)
		}{
			"refused entry": {fixture.refusedLine, func(t *testing.T, path string) { write(t, path, fixture.refused) }},
			"broken YAML":   {"line ", func(t *testing.T, path string) { write(t, path, fixture.usable+"\t- [") }},
			"unknown key":   {"line ", func(t *testing.T, path string) { write(t, path, fixture.usable+"extra: true\n") }},
			"emptied":       {"", func(t *testing.T, path string) { write(t, path, "") }},
			"folder in its place": {"", func(t *testing.T, path string) {
				testutil.FailErr(t, "remove the file", os.Remove(path))
				testutil.FailErr(t, "put a folder there", os.Mkdir(path, 0o700))
			}},
			"broken link": {"", func(t *testing.T, path string) {
				testutil.FailErr(t, "remove the file", os.Remove(path))
				testutil.FailErr(t, "link to a missing file", os.Symlink(path+".missing", path))
			}},
		}
		for name, broken := range breakages {
			t.Run(string(list)+"/"+name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, filepath.FromSlash(fixture.file))
				testutil.FailErr(t, "create the folder", os.MkdirAll(filepath.Dir(path), 0o700))
				start := func() (bool, []securityoverlay.RefusedFile) {
					files := securityoverlay.NewDeviceFiles(dir)
					return fixture.applies(t, files), files.Refused()
				}

				write(t, path, fixture.usable)
				if applies, refused := start(); !applies || len(refused) != 0 {
					t.Fatalf("a usable file: applies = %v, refused = %v", applies, refused)
				}
				broken.apply(t, path)
				for _, when := range []string{"the first start", "the next start"} {
					applies, refused := start()
					if !applies {
						t.Fatalf("%s with an unusable file dropped its protections", when)
					}
					if len(refused) != 1 || refused[0].File != fixture.file || !refused[0].Kept || !strings.Contains(refused[0].Detail, broken.line) {
						t.Fatalf("%s: refused = %+v, want %s with %q", when, refused, fixture.file, broken.line)
					}
				}
				testutil.FailErr(t, "delete the file", os.Remove(path))
				if applies, refused := start(); applies || len(refused) != 0 {
					t.Fatalf("after the file was deleted: applies = %v, refused = %v", applies, refused)
				}

				write(t, path, fixture.refused)
				if applies, refused := start(); applies || len(refused) != 1 || refused[0].Kept {
					t.Fatalf("a file never usable: applies = %v, refused = %v", applies, refused)
				}
			})
		}
	}
}

func write(t *testing.T, path, text string) {
	t.Helper()
	testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(text), 0o600))
}
