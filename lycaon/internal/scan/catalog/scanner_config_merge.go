package catalog

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"gopkg.in/yaml.v3"
)

// ProjectScannersRelPath is the project-tier scanner overlay relative path.
func ProjectScannersRelPath() string { return settingsoverlay.Rel("scanners.yaml") }

// ProjectScannersPath returns {projectDir}/<overlay>/scanners.yaml.
func ProjectScannersPath(projectDir string) string {
	return filepath.Join(projectDir, ProjectScannersRelPath())
}

func loadOptionalScannerConfig(path string) (*ScannerConfig, error) {
	return readScannerFile(path).decode()
}

type scannerFile struct {
	path string
	data []byte
	err  error
}

func readScannerFile(path string) scannerFile {
	data, err := os.ReadFile(path)
	return scannerFile{path: path, data: data, err: err}
}

func (f scannerFile) decode() (*ScannerConfig, error) {
	path, data, err := f.path, f.data, f.err
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var cfg ScannerConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}
