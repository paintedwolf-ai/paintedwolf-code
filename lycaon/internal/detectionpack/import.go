package detectionpack

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/securityoverlay"
)

// Sentinel errors for ImportPack / RemoveDevicePack. API maps these to status codes.
var (
	ErrPackNotFound = errors.New("detection pack not found")
	// ErrPackNotRemovable covers every pack that arrived with an extension pack.
	// Removing one is an uninstall of its provider, not a delete here.
	ErrPackNotRemovable = errors.New("only an imported folder can be removed here")
	ErrPackIDCollision  = errors.New("detection pack id collides")
	ErrPackInvalid      = errors.New("detection pack invalid")
)

const (
	maxFileBytes = 64 * 1024
	maxPackBytes = 4 * 1024 * 1024
)

// ImportRequest validates and optionally copies a pack folder into the device catalog.
type ImportRequest struct {
	SourcePath string // absolute path to a folder containing pack.yaml
	DryRun     bool
	Replace    bool
}

// ImportResult is the preview/commit outcome of ImportPack.
type ImportResult struct {
	Pack          Pack
	RejectedRules []RejectedRule
	Ignored       []string
	// Rehearsal is what the folder's own fixtures.yaml claimed and did not do.
	// Reported, never blocking: the person importing decides whether a miss is
	// acceptable.
	Rehearsal []RehearsalFinding
}

// RejectedRule names a rule file that failed ParseRule.
type RejectedRule struct {
	File   string
	Reason string
}

// ImportPack validates a candidate pack folder and, unless DryRun, copies its
// allowlisted files into <configDir>/detection-packs/<validated id>/.
//
// contributed is the catalog's own packs, which the candidate is checked
// against: an id an extension pack already provides is refused here rather than
// imported into a permanent collision.
func ImportPack(configDir string, contributed []Pack, req ImportRequest) (ImportResult, error) {
	return importPackWithHook(configDir, contributed, req, nil)
}

func importPackWithHook(configDir string, contributed []Pack, req ImportRequest, beforeCommit func() error) (ImportResult, error) {
	var out ImportResult
	if configDir == "" {
		return out, fmt.Errorf("%w: configDir required", ErrPackInvalid)
	}
	sourceRoot, err := openImportSourceRoot(req.SourcePath)
	if err != nil {
		return out, err
	}
	defer func() { _ = sourceRoot.Close() }()

	man, manifestCandidate, err := readImportManifest(sourceRoot)
	if err != nil {
		return out, err
	}
	if err := checkImportCollisions(configDir, contributed, man.ID, req.Replace); err != nil {
		return out, err
	}

	candidates, ignored, totalBytes, err := collectImportCandidates(sourceRoot, manifestCandidate)
	if err != nil {
		return out, err
	}
	out.Ignored = ignored
	if totalBytes > maxPackBytes {
		return out, fmt.Errorf("%w: pack exceeds 4 MiB cap", ErrPackInvalid)
	}
	if ruleFileCount(candidates) > maxRulesPerPack {
		return out, fmt.Errorf("%w: exceeds %d rule files cap", ErrPackInvalid, maxRulesPerPack)
	}

	pack, rejected, err := buildImportPack(man, candidates)
	if err != nil {
		return out, err
	}
	pack, err = applyImportDuplicatePolicy(configDir, contributed, pack)
	if err != nil {
		return out, err
	}
	out.RejectedRules = rejected
	out.Pack = pack
	out.Rehearsal = rehearseImport(pack, candidates)
	if req.DryRun {
		return out, nil
	}
	if beforeCommit != nil {
		if err := beforeCommit(); err != nil {
			return out, err
		}
	}
	if err := commitImport(configDir, man.ID, candidates, req.Replace); err != nil {
		return out, err
	}
	return out, nil
}

func applyImportDuplicatePolicy(configDir string, contributed []Pack, candidate Pack) (Pack, error) {
	current, err := LoadCatalog(Input{ConfigDir: configDir, Contributed: contributed})
	if err != nil {
		return Pack{}, err
	}
	packs := make([]Pack, 0, len(current.Packs)+1)
	for _, pack := range current.Packs {
		if pack.ID != candidate.ID {
			packs = append(packs, pack)
		}
	}
	packs = append(packs, candidate)
	sort.Slice(packs, func(i, j int) bool { return packs[i].ID < packs[j].ID })
	_ = markDuplicateRuleIDs(packs)
	for _, pack := range packs {
		if pack.ID == candidate.ID {
			return pack, nil
		}
	}
	return Pack{}, fmt.Errorf("%w: candidate pack missing after validation", ErrPackInvalid)
}

func openImportSourceRoot(sourcePath string) (*os.Root, error) {
	if !filepath.IsAbs(sourcePath) {
		return nil, fmt.Errorf("%w: path must be absolute", ErrPackInvalid)
	}
	cleaned := filepath.Clean(sourcePath)
	linfo, err := os.Lstat(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect source: %w", ErrPackInvalid, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: source path must not be a symlink", ErrPackInvalid)
	}
	if !linfo.IsDir() {
		return nil, fmt.Errorf("%w: source must be an existing directory", ErrPackInvalid)
	}
	root, err := os.OpenRoot(cleaned)
	if err != nil {
		return nil, fmt.Errorf("%w: open source root: %w", ErrPackInvalid, err)
	}
	fi, err := root.Stat(".")
	if err != nil || !fi.IsDir() || !os.SameFile(linfo, fi) {
		_ = root.Close()
		return nil, fmt.Errorf("%w: source must be an existing directory", ErrPackInvalid)
	}
	return root, nil
}

func readImportManifest(sourceRoot *os.Root) (packManifest, importCandidate, error) {
	var man packManifest
	manData, err := readBoundedFromRoot(sourceRoot, PackManifestFile, maxFileBytes)
	if err != nil {
		if errors.Is(err, ErrPackInvalid) {
			return man, importCandidate{}, err
		}
		return man, importCandidate{}, fmt.Errorf("%w: pack.yaml required: %w", ErrPackInvalid, err)
	}
	if err := yaml.Unmarshal(manData, &man); err != nil {
		return man, importCandidate{}, fmt.Errorf("%w: parse pack.yaml: %w", ErrPackInvalid, err)
	}
	if !packIDPattern.MatchString(man.ID) {
		return man, importCandidate{}, fmt.Errorf("%w: id must match %s", ErrPackInvalid, packIDPattern.String())
	}
	if strings.TrimSpace(man.Label) == "" || strings.TrimSpace(man.Description) == "" {
		return man, importCandidate{}, fmt.Errorf("%w: label and description required", ErrPackInvalid)
	}
	candidate := importCandidate{
		rel:  PackManifestFile,
		size: int64(len(manData)),
		data: manData,
	}
	return man, candidate, nil
}

func readBoundedFromRoot(root *os.Root, rel string, maxBytes int64) ([]byte, error) {
	linfo, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrPackInvalid, rel)
	}
	if linfo.Size() > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds 64 KiB cap: %s", ErrPackInvalid, rel)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	finfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return nil, fmt.Errorf("%w: %s must be a regular file, not a symlink", ErrPackInvalid, rel)
	}
	if finfo.Size() > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds 64 KiB cap: %s", ErrPackInvalid, rel)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: file exceeds 64 KiB cap: %s", ErrPackInvalid, rel)
	}
	return data, nil
}

func checkImportCollisions(configDir string, contributed []Pack, id string, replace bool) error {
	for _, p := range contributed {
		if p.ID != id {
			continue
		}
		if p.ProviderPackID != "" {
			return fmt.Errorf("%w: extension pack %s already provides %q", ErrPackIDCollision, p.ProviderPackID, id)
		}
		return fmt.Errorf("%w: %q is already provided", ErrPackIDCollision, id)
	}
	destDir := filepath.Join(DevicePacksDir(configDir), id)
	if _, err := os.Stat(destDir); err == nil {
		if !replace {
			return fmt.Errorf("%w: device pack %q already exists", ErrPackIDCollision, id)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("%w: stat destination: %w", ErrPackInvalid, err)
	}
	return nil
}

func ruleFileCount(candidates []importCandidate) int {
	n := 0
	for _, c := range candidates {
		if _, ok := RuleRelSlug(c.rel); ok {
			n++
		}
	}
	return n
}

func buildImportPack(man packManifest, candidates []importCandidate) (Pack, []RejectedRule, error) {
	equivalents, _ := sanitizeEquivalents(man.Equivalents)
	pack := Pack{
		ID:          man.ID,
		Label:       man.Label,
		Description: man.Description,
		Source:      SourceDevice,
		Enabled:     true,
		Equivalents: equivalents,
	}
	var rejected []RejectedRule
	var rules []Rule
	for _, c := range candidates {
		slug, isRule := RuleRelSlug(c.rel)
		if !isRule {
			continue
		}
		rule, err := ParseRule(c.data)
		if err != nil {
			rejected = append(rejected, RejectedRule{File: c.rel, Reason: err.Error()})
			continue
		}
		rule.Slug = slug
		rules = append(rules, rule)
	}
	if len(rules) == 0 {
		return Pack{}, rejected, fmt.Errorf("%w: zero parsable rules", ErrPackInvalid)
	}
	pack.Rules = rules
	return pack, rejected, nil
}

// rehearseImport runs the candidate's own fixtures before anything is copied,
// so the preview can say what the rules did rather than only what they claim.
// A folder with no fixtures rehearses nothing and reports nothing.
func rehearseImport(pack Pack, candidates []importCandidate) []RehearsalFinding {
	var data []byte
	found := false
	for _, c := range candidates {
		if c.rel == PackFixturesFile {
			data = c.data
			found = true
			break
		}
	}
	if !found {
		return nil
	}
	corpus, err := ParseFixtures(data)
	if err != nil {
		return []RehearsalFinding{{PackID: pack.ID, Kind: RehearsalUnknownRule, Rule: PackFixturesFile}}
	}
	semantics, err := LoadActionSemantics(securityoverlay.NewDeviceFiles(""))
	if err != nil {
		return nil
	}
	return Rehearse(pack, corpus, semantics)
}

func commitImport(configDir, packID string, candidates []importCandidate, replace bool) error {
	deviceRoot, err := ensureDevicePacksDir(configDir)
	if err != nil {
		return err
	}
	resolvedDeviceRoot, err := filepath.EvalSymlinks(deviceRoot)
	if err != nil {
		return fmt.Errorf("%w: resolve device packs dir: %w", ErrPackInvalid, err)
	}
	if !containedPath(resolvedDeviceRoot, filepath.Join(resolvedDeviceRoot, packID)) {
		return fmt.Errorf("%w: destination escapes device packs directory", ErrPackInvalid)
	}

	stageDir := filepath.Join(deviceRoot, ".import-"+randomHex(8))
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		return fmt.Errorf("%w: stage: %w", ErrPackInvalid, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stageDir)
		}
	}()

	for _, c := range candidates {
		dst := filepath.Join(stageDir, filepath.FromSlash(c.rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return fmt.Errorf("%w: stage mkdir: %w", ErrPackInvalid, err)
		}
		if err := writeStageFileFn(dst, c.data); err != nil {
			return fmt.Errorf("%w: write %s: %w", ErrPackInvalid, c.rel, err)
		}
	}

	finalDir := filepath.Join(deviceRoot, packID)
	var tmpReplace string
	if replace {
		if _, err := os.Stat(finalDir); err == nil {
			tmpReplace = finalDir + ".replaced-" + randomHex(4)
			if err := os.Rename(finalDir, tmpReplace); err != nil {
				return fmt.Errorf("%w: replace backup: %w", ErrPackInvalid, err)
			}
		}
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if tmpReplace != "" {
			_ = os.Rename(tmpReplace, finalDir)
		}
		return fmt.Errorf("%w: commit rename: %w", ErrPackInvalid, err)
	}
	cleanup = false
	if tmpReplace != "" {
		_ = os.RemoveAll(tmpReplace)
	}
	return nil
}

// RemoveDevicePack deletes a device pack directory. A pack an extension
// contributed is refused: it is removed by uninstalling or disabling its
// provider, and a delete here would be undone at the next resolve.
func RemoveDevicePack(configDir string, contributed []Pack, packID string) error {
	if !packIDPattern.MatchString(packID) {
		return fmt.Errorf("%w: invalid pack id", ErrPackInvalid)
	}
	for _, p := range contributed {
		if p.ID == packID {
			return ErrPackNotRemovable
		}
	}
	deviceRoot := DevicePacksDir(configDir)
	resolvedRoot, err := filepath.EvalSymlinks(deviceRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrPackNotFound
		}
		return fmt.Errorf("%w: resolve device packs: %w", ErrPackInvalid, err)
	}
	target := filepath.Join(deviceRoot, packID)
	targetInfo, err := os.Lstat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrPackNotFound
		}
		return fmt.Errorf("%w: inspect pack: %w", ErrPackInvalid, err)
	}
	if targetInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: pack path must not be a symlink", ErrPackInvalid)
	}
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrPackNotFound
		}
		return fmt.Errorf("%w: resolve pack: %w", ErrPackInvalid, err)
	}
	if !containedPath(resolvedRoot, resolvedTarget) {
		return fmt.Errorf("%w: pack path escapes device packs directory", ErrPackInvalid)
	}
	fi, err := os.Stat(resolvedTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrPackNotFound
		}
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: pack path is not a directory", ErrPackInvalid)
	}
	return os.RemoveAll(target)
}

type importCandidate struct {
	rel  string
	size int64
	data []byte
}

func collectImportCandidates(root *os.Root, manifest importCandidate) ([]importCandidate, []string, int64, error) {
	candidates := []importCandidate{manifest}
	var ignored []string
	total := manifest.size
	var ruleCount int

	err := fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if rel == "rules" {
				linfo, statErr := root.Lstat(rel)
				if statErr != nil {
					return statErr
				}
				if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
					ignored = append(ignored, rel+"/")
					return fs.SkipDir
				}
				return nil
			}
			ignored = append(ignored, rel+"/")
			return fs.SkipDir
		}
		if rel == PackManifestFile {
			// Already snapshotted and validated through the held root.
			return nil
		}

		info, err := root.Lstat(rel)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			ignored = append(ignored, rel)
			return nil
		}
		if !allowlistedImportPath(rel) {
			ignored = append(ignored, rel)
			return nil
		}
		if _, isRule := RuleRelSlug(rel); isRule {
			ruleCount++
			if ruleCount > maxRulesPerPack {
				return fmt.Errorf("%w: exceeds %d rule files cap", ErrPackInvalid, maxRulesPerPack)
			}
		}
		data, err := readBoundedFromRoot(root, rel, maxFileBytes)
		if err != nil {
			return err
		}
		n := int64(len(data))
		if n > maxPackBytes-total {
			return fmt.Errorf("%w: pack exceeds 4 MiB cap", ErrPackInvalid)
		}
		total += n
		candidates = append(candidates, importCandidate{rel: rel, size: n, data: data})
		return nil
	})
	if err != nil {
		return nil, ignored, total, err
	}
	return candidates, ignored, total, nil
}

func allowlistedImportPath(rel string) bool {
	rel = filepath.ToSlash(rel)
	switch rel {
	case PackManifestFile, PackFixturesFile:
		return true
	}
	_, isRule := RuleRelSlug(rel)
	return isRule
}

func ensureDevicePacksDir(configDir string) (string, error) {
	dir := DevicePacksDir(configDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("%w: mkdir device packs: %w", ErrPackInvalid, err)
	}
	return dir, nil
}

// writeStageFileFn writes one snapshotted candidate into the staging directory; tests may override it.
var writeStageFileFn = writeStageFile

func writeStageFile(dst string, data []byte) error {
	if int64(len(data)) > maxFileBytes {
		return fmt.Errorf("%w: file exceeds 64 KiB cap: %s", ErrPackInvalid, filepath.Base(dst))
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304
	if err != nil {
		return err
	}
	_, wErr := out.Write(data)
	return errors.Join(wErr, out.Close())
}

func containedPath(root, target string) bool {
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	if root == target {
		return true
	}
	sep := string(os.PathSeparator)
	return strings.HasPrefix(target, root+sep)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte("fallback00"))[:n*2]
	}
	return hex.EncodeToString(b)
}
