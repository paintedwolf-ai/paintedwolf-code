package profiles

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/api"
)

type cachedPostureOverlay struct {
	fingerprint string
	registry    *PostureRegistry
}

// WarmPostureOverlay validates and caches a posture overlay.
func (m *Service) WarmPostureOverlay(projectDir string) error {
	if m == nil || m.postures == nil {
		return nil
	}
	_, err := m.loadPostureOverlays([]string{projectDir})
	return err
}

// WarmPostureOverlayForProject warms an admitted posture overlay.
func (m *Service) WarmPostureOverlayForProject(p *project.Project, projectDir string) error {
	if m == nil || m.postures == nil {
		return nil
	}
	if p == nil || m.trustSurfaces == nil {
		return nil
	}
	if !m.trustSurfaces.Applies(projectcontrib.SurfaceProjectSettings, *p) {
		return nil
	}
	_, err := m.loadPostureOverlays([]string{projectDir})
	return err
}

// EffectivePostures merges applicable posture overlays.
func (m *Service) EffectivePostures(ctx context.Context, sess *api.Session) (*PostureRegistry, error) {
	if m == nil || m.postures == nil {
		return nil, nil
	}
	if sess == nil {
		return m.postures, nil
	}
	if !m.workspace.Applies(ctx, projectcontrib.SurfaceProjectSettings, sess) {
		return m.postures, nil
	}
	projectDirs := m.workspace.SettingsRoots(ctx, sess)
	if len(projectDirs) == 0 {
		return m.postures, nil
	}
	return m.loadPostureOverlays(projectDirs)
}

func readPostureOverlayFiles(dirs []string) (string, [][]byte, error) {
	var b strings.Builder
	var files [][]byte
	seen := map[string]struct{}{}
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if _, exists := seen[dir]; exists {
			continue
		}
		seen[dir] = struct{}{}
		path := filepath.Join(dir, settingsoverlay.DirName(), "postures.yaml")
		b.WriteString(filepath.Clean(dir))
		b.WriteByte('\x00')
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				b.WriteString("absent\x00")
				continue
			}
			return "", nil, err
		}
		if info.IsDir() {
			b.WriteString("dir\x00")
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", nil, err
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&b, "%x\x00", sum)
		files = append(files, data)
	}
	return b.String(), files, nil
}

func (m *Service) loadPostureOverlays(dirs []string) (*PostureRegistry, error) {
	if err := settingsoverlay.CheckFormats(dirs); err != nil {
		return nil, err
	}
	key := project.OverlayCacheKey(dirs)
	if key == "" {
		return m.postures, nil
	}
	fingerprint, files, err := readPostureOverlayFiles(dirs)
	if err != nil {
		return nil, err
	}
	if cached, ok := m.postureOverlay.Load(key); ok && cached.fingerprint == fingerprint {
		return cached.registry, nil
	}
	merged := m.postures
	for _, data := range files {
		merged, err = mergePostureOverlayBytes(merged, data)
		if err != nil {
			return nil, err
		}
	}
	m.postureOverlay.Store(key, cachedPostureOverlay{fingerprint: fingerprint, registry: merged})
	return merged, nil
}
