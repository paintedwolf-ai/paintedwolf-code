package library

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fatih/semgroup"
	scalibr "github.com/google/osv-scalibr"
	cpb "github.com/google/osv-scalibr/binary/proto/config_go_proto"
	"github.com/google/osv-scalibr/enricher/vulnmatch/osvlocal"
	"github.com/google/osv-scalibr/extractor/filesystem"
	scalibrfs "github.com/google/osv-scalibr/fs"
	"github.com/google/osv-scalibr/inventory"
	"github.com/google/osv-scalibr/plugin"
	pluginconfig "github.com/google/osv-scalibr/plugin/config"
	"github.com/google/osv-scalibr/plugin/list"
	gconfig "github.com/zricethezav/gitleaks/v8/config"
	"github.com/zricethezav/gitleaks/v8/detect"
	"github.com/zricethezav/gitleaks/v8/report"
	"github.com/zricethezav/gitleaks/v8/sources"

	"github.com/lycaon/lycaon/internal/advisory"
	"github.com/lycaon/lycaon/internal/advisory/severity"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scansourceview "github.com/lycaon/lycaon/internal/scan/sourceview"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/pkg/api"
)

// Library scanner implementation names.
const (
	ImplOSVScalibr = "osv_scalibr"
	ImplGitleaks   = "gitleaks"
)

// ScalibrScanner reports known vulnerabilities in project dependencies.
type ScalibrScanner struct {
	id string
	// advisories holds a provisioned OSV export cache
	// (osv-scalibr/<ecosystem>/all.zip). When empty, the host cache refreshes
	// from the bundled advisory endpoint.
	advisories string
}

// NewScalibrScanner returns a dependency scanner with driver id id, the
// catalog entry's id.
func NewScalibrScanner(id string) *ScalibrScanner {
	return &ScalibrScanner{id: id}
}

// NewProvisionedScalibrScanner matches against the OSV export already under
// dir and never contacts the advisory endpoint.
func NewProvisionedScalibrScanner(id, dir string) *ScalibrScanner {
	scanner := NewScalibrScanner(id)
	scanner.advisories = dir
	return scanner
}

func (s *ScalibrScanner) ID() string { return s.id }

func (s *ScalibrScanner) Categories() []api.ScanCategory {
	return scanoutput.SecurityCategories(api.ScanCategorySCA)
}

func (s *ScalibrScanner) Run(ctx context.Context, req scan.ScanRequest) (*scanoutput.Result, error) {
	projectDir := strings.TrimSpace(req.ProjectDir)
	if projectDir == "" {
		return nil, fmt.Errorf("project dir required")
	}
	if err := scansourceview.AssertScanPathWithinProject(projectDir, projectDir); err != nil {
		return nil, err
	}

	cacheDir, download := s.advisories, false
	if cacheDir == "" {
		dir, err := project.EnsureOSVCacheDir("")
		if err != nil {
			return nil, err
		}
		cacheDir, download = dir, true
	}
	if _, err := severity.Default(); err != nil {
		return nil, err
	}
	pluginCfg := &pluginconfig.PluginConfig{
		ClientFactories: advisoryClients(),
		ProtoConfig: &cpb.PluginConfig{
			PluginSpecific: []*cpb.PluginSpecificConfig{
				{
					Config: &cpb.PluginSpecificConfig_Osvlocal{
						Osvlocal: osvLocalConfig(cacheDir, download),
					},
				},
			},
		},
	}

	plugins, err := list.FromNames(dependencyReaders(), pluginCfg)
	if err != nil {
		return nil, fmt.Errorf("scalibr plugins: %w", err)
	}
	for i, found := range plugins {
		if reader, ok := found.(filesystem.Extractor); ok {
			plugins[i] = accountingReader{reader}
		}
	}
	subject := scan.DiagnosticSubject{Stream: scan.DiagnosticReport, Categories: s.Categories()}
	matcher, err := osvlocal.New(pluginCfg)
	if err != nil {
		return nil, fmt.Errorf("scalibr advisories: %w", err)
	}
	advisories := &advisoryMatcher{Enricher: matcher, subject: subject}
	plugins = append(plugins, advisories)

	capabilities := scalibrCapabilities()
	plugins = plugin.FilterByCapabilities(plugins, capabilities)

	files, err := newDependencyFiles(plugins, pluginCfg)
	if err != nil {
		return nil, fmt.Errorf("scalibr readers: %w", err)
	}

	cfg := &scalibr.ScanConfig{
		Plugins: plugins,
		// Chooses no reader: it sees each file that the scan considers.
		ExtractorOverride: files.observe,
		ScanRoots:         scalibrfs.RealFSScanRoots(projectDir),
		UseGitignore:      true,
		Capabilities:      capabilities,
		DirsToSkip: []string{
			filepath.Join(projectDir, settingsoverlay.DirName()),
		},
	}
	if len(req.Paths) > 0 {
		cfg.PathsToExtract = scan.EffectiveScanTargets(projectDir, req.Paths)
		for _, target := range cfg.PathsToExtract {
			if err := scansourceview.AssertScanPathWithinProject(projectDir, target); err != nil {
				return nil, err
			}
		}
	}
	if err := cfg.EnableRequiredPlugins(); err != nil {
		return nil, fmt.Errorf("scalibr enable plugins: %w", err)
	}

	sr := scalibr.New().Scan(ctx, cfg)
	// A canceled plugin reports the cancellation as an error of the file it was at.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gaps, err := scalibrGaps(sr, subject)
	if err != nil {
		return nil, err
	}
	findings, unmatched := mapPackageVulns(sr.Inventory.PackageVulns, projectDir, s.id)
	return &scanoutput.Result{
		ScannedPaths:  files.considered,
		FindingsCount: len(findings),
		Categories:    s.Categories(),
		Findings:      findings,
		Warnings:      slices.Concat(gaps, files.gaps(gaps), advisories.unchecked.gaps(), unmatched),
	}, nil
}

// mapPackageVulns turns matched records into findings, then folds the records
// that describe one vulnerability in one package (an ecosystem database record
// and its GHSA twin both match) into a single row keyed by the canonical id. A
// record without an id cannot be told from another in the same package, so it
// is kept and also leaves a gap.
func mapPackageVulns(vulns []*inventory.PackageVuln, projectDir, driverID string) ([]api.SecurityFinding, []api.ScanWarning) {
	var gaps []api.ScanWarning
	out := make([]api.SecurityFinding, 0, len(vulns))
	categories := scanoutput.SecurityCategories(api.ScanCategorySCA)
	for _, pv := range vulns {
		if pv == nil || pv.Vulnerability == nil {
			gaps = append(gaps, api.ScanWarning{Kind: api.ScanWarningTargetUnscanned, Message: "the scanner matched an advisory without its record"})
			continue
		}
		adv, level := packageAdvisory(pv)
		ruleID, msg := advisory.RuleID(adv), adv.OSVID
		if ruleID == "" {
			ruleID, msg = driverID+":finding", "an advisory without an id"
		}
		if pv.Vulnerability.Summary != "" {
			msg = pv.Vulnerability.Summary
		}
		var locations []api.SecurityFindingLocation
		if pv.Package != nil {
			if path := pv.Package.Location.PathOrEmpty(); path != "" {
				uri := path
				if rel, err := filepath.Rel(projectDir, uri); err == nil {
					uri = rel
				}
				locations = append(locations, api.SecurityFindingLocation{URI: uri})
			}
			for _, loc := range pv.Package.Location.Related {
				if loc.File != nil && loc.File.Path != "" {
					uri := loc.File.Path
					if rel, err := filepath.Rel(projectDir, uri); err == nil {
						uri = rel
					}
					locations = append(locations, api.SecurityFindingLocation{URI: uri})
				}
			}
		}
		if adv.OSVID == "" {
			gap := api.ScanWarning{Kind: api.ScanWarningTargetUnscanned, Message: "a matched advisory has no id"}
			if len(locations) > 0 {
				gap.File = locations[0].URI
			}
			gaps = append(gaps, gap)
		}
		out = append(out, scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID:   driverID,
			ToolName:   "osv-scalibr",
			RuleID:     ruleID,
			Level:      level,
			Message:    msg,
			Kind:       api.FindingKindSCA,
			Locations:  locations,
			Advisory:   adv,
			Categories: categories,
		}))
	}
	return scanfindings.MergeByAdvisory(out), gaps
}

func scalibrCapabilities() *plugin.Capabilities {
	osType := plugin.OSUnknown
	switch (hostos.Host{}).CatalogPlatform() {
	case hostos.CatalogLinux:
		osType = plugin.OSLinux
	case hostos.CatalogMacOS:
		osType = plugin.OSMac
	case hostos.CatalogWindows:
		osType = plugin.OSWindows
	case hostos.CatalogUnsupported:
		osType = plugin.OSUnknown
	}
	return &plugin.Capabilities{
		OS:            osType,
		Network:       plugin.NetworkOnline,
		DirectFS:      true,
		RunningSystem: true,
	}
}

// GitleaksScanner reports secrets at rest using the scanner catalog profile.
type GitleaksScanner struct {
	fingerprinter *secretmatch.Fingerprinter
	id            string
	jobs          int
	config        gconfig.Config
	profile       *secretmatch.ScannerProfile
}

// GitleaksOptions configures a GitleaksScanner; zero fields use defaults.
type GitleaksOptions struct {
	Fingerprinter *secretmatch.Fingerprinter
	ID            string
	Jobs          int
}

// NewGitleaksScanner compiles the bundled scanner profile.
func NewGitleaksScanner(opts GitleaksOptions) (*GitleaksScanner, error) {
	profile, err := secretmatch.BuildScannerProfile()
	if err != nil {
		return nil, fmt.Errorf("gitleaks catalog: %w", err)
	}
	cfg := profile.Config()
	if err := applyGitleaksLycaonExclude(&cfg); err != nil {
		return nil, fmt.Errorf("gitleaks allowlist: %w", err)
	}
	id := opts.ID
	jobs := opts.Jobs
	if jobs <= 0 {
		jobs = 2
	}
	return &GitleaksScanner{id: id, jobs: jobs, config: cfg, profile: profile, fingerprinter: opts.Fingerprinter}, nil
}

func (g *GitleaksScanner) ID() string { return g.id }

func (g *GitleaksScanner) Categories() []api.ScanCategory {
	return scanoutput.SecurityCategories(api.ScanCategorySecret)
}

func (g *GitleaksScanner) Run(ctx context.Context, req scan.ScanRequest) (*scanoutput.Result, error) {
	projectDir := strings.TrimSpace(req.ProjectDir)
	if projectDir == "" {
		return nil, fmt.Errorf("project dir required")
	}
	targets := scan.EffectiveScanTargets(projectDir, req.Paths)
	for _, target := range targets {
		if err := scansourceview.AssertScanPathWithinProject(projectDir, target); err != nil {
			return nil, err
		}
	}

	detector := detect.NewDetector(g.config)
	sem := semgroup.NewGroup(ctx, int64(g.jobs))
	detector.Sema = sem
	var raw []report.Finding
	unread := &unreadFiles{}
	for _, target := range targets {
		src := &reportingFiles{files: &sources.Files{Path: target, Sema: sem, Config: &detector.Config}, unread: unread}
		fileCtx, stop := context.WithCancel(ctx)
		if req.FileTimeout > 0 {
			fileCtx, stop = context.WithTimeout(ctx, req.FileTimeout)
		}
		found, err := detector.DetectSource(fileCtx, src)
		stop()
		if err != nil {
			// One file over its budget is a named gap, not a stalled run.
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				unread.add(unreadFile{path: target}, fmt.Sprintf("file exceeded the %s per-file time budget", req.FileTimeout))
				continue
			}
			return nil, fmt.Errorf("gitleaks scan %q: %w", target, err)
		}
		raw = append(raw, found...)
	}

	raw = filterGitleaksFindings(g.profile, raw)
	findings := make([]api.SecurityFinding, 0, len(raw))
	var identities []scanoutput.SecretIdentity
	secretCats := scanoutput.SecurityCategories(api.ScanCategorySecret)
	for i := range raw {
		f := &raw[i]
		secret := f.Secret
		if secret == "" {
			secret = f.Match
		}
		ruleID := secretmatch.CatalogRuleID(f.RuleID)
		if g.fingerprinter != nil && secret != "" {
			identities = append(identities, scanoutput.SecretIdentity{FindingIndex: len(findings), ValueFingerprint: string(g.fingerprinter.Fingerprint(secret))})
		}
		findings = append(findings, scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID:   g.id,
			ToolName:   "Gitleaks",
			RuleID:     ruleID,
			Level:      api.FindingLevelHigh,
			Message:    f.Description,
			Kind:       api.FindingKindSecret,
			Locations:  []api.SecurityFindingLocation{{URI: f.File, StartLine: f.StartLine}},
			Categories: secretCats,
		}))
		clearGitleaksFinding(f)
	}
	return &scanoutput.Result{
		SecretIdentities: identities,
		// Each target was read or has a gap. Without named files nobody listed them.
		ScannedPaths:  slices.Clone(req.Paths),
		FindingsCount: len(findings),
		Categories:    g.Categories(),
		Findings:      findings,
		Warnings:      unread.gaps(),
	}, nil
}

type gitleaksFindingKey struct {
	file       string
	line       int
	lineOffset int
	secret     [sha256.Size]byte
}

func filterGitleaksFindings(profile *secretmatch.ScannerProfile, raw []report.Finding) []report.Finding {
	out := make([]report.Finding, 0, len(raw))
	bySpan := make(map[gitleaksFindingKey]int, len(raw))
	for i := range raw {
		secret := raw[i].Secret
		if secret == "" {
			secret = raw[i].Match
		}
		if !profile.Accept(raw[i].RuleID, secret) || secretmatch.WithinReferenceTokens(raw[i].Line, secret) {
			clearGitleaksFinding(&raw[i])
			continue
		}
		key := gitleaksFindingKey{
			file: raw[i].File, line: raw[i].StartLine,
			lineOffset: strings.Index(raw[i].Line, secret), secret: sha256.Sum256([]byte(secret)),
		}
		if previous, duplicate := bySpan[key]; duplicate {
			if profile.PreferFinding(raw[i].RuleID, out[previous].RuleID) {
				clearGitleaksFinding(&out[previous])
				out[previous] = raw[i]
				clearGitleaksFinding(&raw[i])
			} else {
				clearGitleaksFinding(&raw[i])
			}
			continue
		}
		bySpan[key] = len(out)
		out = append(out, raw[i])
		clearGitleaksFinding(&raw[i])
	}
	return out
}

func clearGitleaksFinding(finding *report.Finding) {
	if finding == nil {
		return
	}
	finding.Secret, finding.Match, finding.Line = "", "", ""
	finding.Fragment = nil
}

// osvLocalConfig points the local matcher at the advisory class's endpoint.
func osvLocalConfig(cacheDir string, download bool) *cpb.OSVLocalConfig {
	return &cpb.OSVLocalConfig{
		LocalPath: cacheDir,
		Download:  download,
		RemoteHost: egressclass.RequireSingleFixedEndpoint(
			egressclass.OSVAdvisoryDownload,
			egressclass.HTTPDownload,
		),
	}
}
