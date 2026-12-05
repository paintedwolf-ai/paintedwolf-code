package gitengine

import (
	"fmt"
	"runtime"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

type pinFile struct {
	GitVersion string                 `yaml:"git_version"`
	LFSVersion string                 `yaml:"lfs_version"`
	Platforms  map[string]platformPin `yaml:"platforms"`
}

type platformPin struct {
	GitVersion      string `yaml:"git_version,omitempty"`
	LFSVersion      string `yaml:"lfs_version,omitempty"`
	URL             string `yaml:"url"`
	Build           string `yaml:"build"`
	ReportedVersion string `yaml:"reported_version"`
	SHA256          string `yaml:"sha256"`
}

var (
	pinOnce        sync.Once
	pinGit         string
	pinReportedGit string
	pinErr         error
)

func resolvePlatformVersions(p pinFile, goos, goarch string) (gitVersion, lfsVersion, reportedVersion string, err error) {
	platform, ok := p.Platforms[platformKey(goos, goarch)]
	if !ok {
		return "", "", "", fmt.Errorf("gitengine: pin.yaml missing platform entry for %s/%s", goos, goarch)
	}
	gitVersion = strings.TrimSpace(platform.GitVersion)
	if gitVersion == "" {
		gitVersion = strings.TrimSpace(p.GitVersion)
	}
	if gitVersion == "" {
		return "", "", "", fmt.Errorf("gitengine: pin.yaml missing git_version")
	}
	lfsVersion = strings.TrimSpace(platform.LFSVersion)
	if lfsVersion == "" {
		lfsVersion = strings.TrimSpace(p.LFSVersion)
	}
	reportedVersion = strings.TrimSpace(platform.ReportedVersion)
	if reportedVersion == "" {
		return "", "", "", fmt.Errorf("gitengine: pin.yaml missing reported version for %s/%s", goos, goarch)
	}
	return gitVersion, lfsVersion, reportedVersion, nil
}

func loadPinnedGitVersion() (string, error) {
	pinOnce.Do(func() {
		data, err := config.Read(config.GitEnginePin)
		if err != nil {
			pinErr = err
			return
		}
		var p pinFile
		if err := config.DecodeYAML(data, &p); err != nil {
			pinErr = err
			return
		}
		gitVersion, _, reportedVersion, err := resolvePlatformVersions(p, runtime.GOOS, runtime.GOARCH)
		if err != nil {
			pinErr = err
			return
		}
		pinGit = gitVersion
		pinReportedGit = reportedVersion
	})
	return pinGit, pinErr
}

func loadPinnedReportedVersion() (string, error) {
	if _, err := loadPinnedGitVersion(); err != nil {
		return "", err
	}
	return pinReportedGit, nil
}

func platformKey(goos, goarch string) string {
	return goos + "-" + goarch
}
