package programtest

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

//go:embed testdata/compatibility-inventory/*.json
var compatibilityInventoryFS embed.FS

// ScaleCorpusSeed is the fixed deterministic seed for the IS01/acceptance scale corpus.
const ScaleCorpusSeed uint64 = 701

// ScaleCorpusOptions configures the deterministic scale tree generator.
type ScaleCorpusOptions struct {
	Dirs             int    // e.g. 1000 for 100k, 100 for 10k, 0 for empty
	FilesPerDir      int    // e.g. 100
	TargetCount      int    // default 10 uniquely named targets in first 10 shuffled dirs
	SharedPrefixDecl int    // default 250 distinct files sharing declaration prefix SearchSource
	IncludeDecoys    bool   // create sibling-checkout and denied-root decoys outside main root
	Seed             uint64 // defaults to ScaleCorpusSeed (701)
}

// ScaleCorpusManifest records exact generated locations and deterministic content hash.
type ScaleCorpusManifest struct {
	Seed            uint64   `json:"seed"`
	RootDir         string   `json:"root_dir"`
	SiblingDir      string   `json:"sibling_dir,omitempty"`
	DeniedDir       string   `json:"denied_dir,omitempty"`
	Dirs            int      `json:"dirs"`
	Files           int      `json:"files"`
	HalfMatchCount  int      `json:"half_match_count"`
	TargetPaths     []string `json:"target_paths"`
	PrefixDeclPaths []string `json:"prefix_decl_paths"`
	FixtureSHA256   string   `json:"fixture_sha256"`
}

// GenerateScaleCorpus creates the deterministic seed-701 scale corpus under rootDir
// (and optional unselected sibling/denied decoy directories under parentDir).
func GenerateScaleCorpus(tb testing.TB, parentDir string, opts ScaleCorpusOptions) ScaleCorpusManifest {
	tb.Helper()
	seed := opts.Seed
	if seed == 0 {
		seed = ScaleCorpusSeed
	}
	targetCount := opts.TargetCount
	if targetCount == 0 && opts.Dirs > 0 {
		targetCount = min(10, opts.Dirs)
	}
	sharedDecl := opts.SharedPrefixDecl
	if sharedDecl == 0 && opts.Dirs*opts.FilesPerDir > 0 {
		sharedDecl = min(250, opts.Dirs*opts.FilesPerDir)
	}

	rootDir := filepath.Join(parentDir, "checkout")
	testutil.FailErr(tb, "mkdir checkout", os.MkdirAll(rootDir, 0o750))

	manifest := ScaleCorpusManifest{
		Seed:    seed,
		RootDir: rootDir,
		Dirs:    opts.Dirs,
	}

	// Select target directories deterministically using SHA-256(seed:dir) order
	// so Go and Python (CF06/CF07) choose identical directories and hashes.
	type dirRank struct {
		dir  int
		rank [32]byte
	}
	ranks := make([]dirRank, opts.Dirs)
	for d := 0; d < opts.Dirs; d++ {
		ranks[d] = dirRank{dir: d, rank: sha256.Sum256([]byte(fmt.Sprintf("%d:%04d", seed, d)))}
	}
	sort.Slice(ranks, func(i, j int) bool {
		for k := range 32 {
			if ranks[i].rank[k] != ranks[j].rank[k] {
				return ranks[i].rank[k] < ranks[j].rank[k]
			}
		}
		return ranks[i].dir < ranks[j].dir
	})
	targetDirs := make(map[int]int, targetCount)
	for i := 0; i < targetCount && i < len(ranks); i++ {
		targetDirs[ranks[i].dir] = i
	}

	hasher := sha256.New()
	halfPerDir := opts.FilesPerDir / 2
	fileSeq := 0
	for d := 0; d < opts.Dirs; d++ {
		dirRel := fmt.Sprintf("d%04d", d)
		dirAbs := filepath.Join(rootDir, dirRel)
		testutil.FailErr(tb, "mkdir scale dir", os.MkdirAll(dirAbs, 0o750))

		targetIdx, isTargetDir := targetDirs[d]
		for f := 0; f < opts.FilesPerDir; f++ {
			var name string
			if isTargetDir {
				switch {
				case f == 0:
					name = fmt.Sprintf("crossbar_target_%02d.go", targetIdx)
				case f <= halfPerDir:
					name = fmt.Sprintf("half_f%06d.go", fileSeq)
					manifest.HalfMatchCount++
				default:
					name = fmt.Sprintf("rest_f%06d.go", fileSeq)
				}
			} else if f < halfPerDir {
				name = fmt.Sprintf("half_f%06d.go", fileSeq)
				manifest.HalfMatchCount++
			} else {
				name = fmt.Sprintf("rest_f%06d.go", fileSeq)
			}
			rel := dirRel + "/" + name
			var declName string
			if fileSeq < sharedDecl {
				declName = fmt.Sprintf("SearchSourceItem%03d", fileSeq)
				manifest.PrefixDeclPaths = append(manifest.PrefixDeclPaths, rel)
			} else {
				declName = fmt.Sprintf("Sym%06d", fileSeq)
			}
			body := fmt.Sprintf("package %s\n\nfunc %s() int { return %d }\n", dirRel, declName, fileSeq)
			if isTargetDir && f == 0 {
				body += "// xqztarget marker\n"
				manifest.TargetPaths = append(manifest.TargetPaths, rel)
			}
			testutil.FailErr(tb, "write scale file", writeCorpusFile(dirAbs, name, []byte(body)))
			_, _ = fmt.Fprintf(hasher, "%s\x00%s\x00", rel, body)
			fileSeq++
		}
	}
	manifest.Files = fileSeq
	sort.Strings(manifest.TargetPaths)
	sort.Strings(manifest.PrefixDeclPaths)

	if opts.IncludeDecoys && targetCount > 0 {
		siblingDir := filepath.Join(parentDir, "sibling-checkout")
		deniedDir := filepath.Join(parentDir, "denied-root")
		testutil.FailErr(tb, "mkdir sibling", os.MkdirAll(siblingDir, 0o750))
		testutil.FailErr(tb, "mkdir denied", os.MkdirAll(deniedDir, 0o750))
		manifest.SiblingDir = siblingDir
		manifest.DeniedDir = deniedDir
		half := max(1, targetCount/2)
		for i := 0; i < targetCount; i++ {
			name := fmt.Sprintf("crossbar_target_%02d.go", i)
			body := fmt.Sprintf("package decoy\n\nfunc SearchSourceDecoy%02d() int { return %d }\n", i, i)
			dest := siblingDir
			if i >= half {
				dest = deniedDir
			}
			testutil.FailErr(tb, "write decoy", writeCorpusFile(dest, name, []byte(body)))
		}
	}

	manifest.FixtureSHA256 = hex.EncodeToString(hasher.Sum(nil))
	return manifest
}

func writeCorpusFile(root, rel string, data []byte) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: rel},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
	})
	return err
}

// AdversarialCorpusManifest records created adversarial paths and platform notes.
type AdversarialCorpusManifest struct {
	RootDir           string   `json:"root_dir"`
	DeniedDir         string   `json:"denied_dir,omitempty"`
	HasLFName         bool     `json:"has_lf_name"`
	HasSymlinkLoop    bool     `json:"has_symlink_loop"`
	PlatformNotes     []string `json:"platform_notes"`
	DeterministicHash string   `json:"deterministic_hash"`
}

// GenerateAdversarialCorpus populates rootDir with A01/A02/A06/A08/A11/A12/A14
// correctness fixtures and registers cleanup for permission-restricted directories.
func GenerateAdversarialCorpus(tb testing.TB, rootDir string) AdversarialCorpusManifest {
	tb.Helper()
	testutil.FailErr(tb, "mkdir adversarial root", os.MkdirAll(rootDir, 0o750))

	m := AdversarialCorpusManifest{RootDir: rootDir}
	files := map[string]string{
		".gitignore":            "ignored.go\n!kept.go\nbuild_ignored/\n",
		".hidden.go":            "package hidden\nfunc HiddenFunc() {}\n",
		".secret/nested.go":     "package secret\nfunc SecretFunc() {}\n",
		"ignored.go":            "package main\nfunc IgnoredFunc() {}\n",
		"kept.go":               "package main\nfunc KeptFunc() {}\n",
		"build_ignored/skip.go": "package skip\nfunc SkipFunc() {}\n",
		"a-b/x.go":              "package ab1\nfunc PunctHyphen() {}\n",
		"a.b/x.go":              "package ab2\nfunc PunctDot() {}\n",
		"a/b/x.go":              "package ab3\nfunc PunctSlash() {}\n",
		"a_b/x.go":              "package ab4\nfunc PunctUnderscore() {}\n",
		"a!b/x.go":              "package ab5\nfunc PunctBang() {}\n",
		"dir.go/nested.go":      "package dirgo\nfunc DirNamedLikeFile() {}\n",
		"café.go":               "package utf8\nfunc CafeFunc() {}\n",
		"demo.c":                "int SearchSource(void) { return 1; }\nint SearchSocket(void) { return 2; }\n",
		"demo.py":               "def SearchSourcePy():\n    return 1\n",
		"demo.ts":               "export function SearchSourceTs(): number { return 1; }\n",
		"demo.rs":               "pub fn search_source_rs() -> i32 { 1 }\n",
		"tags":                  "!_TAG_FILE_SORTED\t1\t/0=unsorted, 1=sorted, 2=foldcase/\nSearchSocket\tdemo.c\t2;\"\tkind:f\tline:2\nSearchSource\tdemo.c\t1;\"\tkind:f\tline:1\n",
		"tags.unsorted":         "!_TAG_FILE_SORTED\t0\t/0=unsorted/\nZeta\tdemo.c\t2;\"\tkind:f\tline:2\nAlpha\tdemo.c\t1;\"\tkind:f\tline:1\n",
		"tags.foldcase":         "!_TAG_FILE_SORTED\t2\t/2=foldcase/\nalpha\tdemo.c\t1;\"\tkind:f\tline:1\nBeta\tdemo.c\t2;\"\tkind:f\tline:2\n",
		"tags.malformed":        "broken-line-without-tabs\n",
	}

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	hasher := sha256.New()
	for _, rel := range keys {
		testutil.FailErr(tb, "write "+rel, writeCorpusFile(rootDir, filepath.FromSlash(rel), []byte(files[rel])))
		_, _ = fmt.Fprintf(hasher, "%s\x00%s\n", rel, files[rel])
	}

	if runtime.GOOS != "windows" {
		// LF-containing filename (POSIX only)
		if err := writeCorpusFile(rootDir, "line\nbreak.txt", []byte("lf file\n")); err == nil {
			m.HasLFName = true
		}
		// Symlinks: file link, dir link, broken link, loop link
		_ = os.Symlink("demo.c", filepath.Join(rootDir, "link_to_demo.c"))
		_ = os.Symlink("a-b", filepath.Join(rootDir, "link_to_dir"))
		_ = os.Symlink("nonexistent_target", filepath.Join(rootDir, "broken_link"))
		if err := os.Symlink(".", filepath.Join(rootDir, "loop_link")); err == nil {
			m.HasSymlinkLoop = true
		}
		// Denied directory (skip if running as root where chmod 0000 still allows read)
		if os.Geteuid() != 0 {
			denied := filepath.Join(rootDir, "denied_dir")
			testutil.FailErr(tb, "mkdir denied_dir", os.MkdirAll(denied, 0o750))
			testutil.FailErr(tb, "write denied_dir/hidden.go", writeCorpusFile(denied, "hidden.go", []byte("package denied\n")))
			testutil.FailErr(tb, "chmod denied_dir 0000", os.Chmod(denied, 0o000))
			m.DeniedDir = denied
			tb.Cleanup(func() { _ = os.Chmod(denied, 0o700) }) // #nosec G302 -- restore directory traversal for test cleanup
		} else {
			m.PlatformNotes = append(m.PlatformNotes, "running as euid 0; chmod 0000 directory denial skipped")
		}
		if runtime.GOOS == "darwin" {
			m.PlatformNotes = append(m.PlatformNotes, "darwin APFS enforces valid UTF-8 and NFD/NFC normalization; non-UTF-8 byte-name fixture runs on Linux")
		}
	} else {
		m.PlatformNotes = append(m.PlatformNotes, "windows forbids LF in filenames and POSIX chmod 0000; equivalent Unicode/ACL cases apply")
	}

	m.DeterministicHash = hex.EncodeToString(hasher.Sum(nil))
	return m
}

// NormalizedProgramOutcome strips run IDs and transient timing from a ProgramOutcome
// for deterministic parity comparisons across catalog on/off and base/candidate runs.
type NormalizedProgramOutcome struct {
	Outcome          string `json:"outcome,omitempty"`
	State            string `json:"state"`
	Status           int    `json:"status"`
	StopCode         string `json:"stop_code,omitempty"`
	StdoutSHA256     string `json:"stdout_sha256"`
	StdoutBytes      int    `json:"stdout_bytes"`
	Stderr           string `json:"stderr"`
	Truncated        bool   `json:"truncated,omitempty"`
	RefusalCode      string `json:"refusal_code,omitempty"`
	ExecutedChildren int    `json:"executed_children"`
	CompletedEffects int    `json:"completed_effects"`
	UncertainEffects int    `json:"uncertain_effects"`
}

// NormalizeProgramOutcome extracts stable semantic fields from a ProgramOutcome.
func NormalizeProgramOutcome(out command.ProgramOutcome) NormalizedProgramOutcome {
	sum := sha256.Sum256([]byte(out.Stdout))
	n := NormalizedProgramOutcome{
		Outcome:          out.Outcome,
		State:            out.State,
		Status:           out.Status,
		StopCode:         out.StopCode,
		StdoutSHA256:     hex.EncodeToString(sum[:]),
		StdoutBytes:      len(out.Stdout),
		Stderr:           strings.TrimSpace(out.Stderr),
		Truncated:        out.Truncated,
		ExecutedChildren: out.ExecutedChildren,
		CompletedEffects: out.CompletedEffects,
		UncertainEffects: out.UncertainEffects,
	}
	if out.Refusal != nil {
		n.RefusalCode = out.Refusal.Code
	}
	return n
}

// CompatibilityFlagEntry is one row in the frozen fzf or readtags compatibility inventory.
type CompatibilityFlagEntry struct {
	Canonical    string   `json:"canonical"`
	Spellings    []string `json:"spellings"`
	Owner        string   `json:"owner"`
	Modes        []string `json:"modes"`
	UpstreamRef  string   `json:"upstream_ref"`
	ComparisonID string   `json:"comparison_id"`
	FixtureID    string   `json:"fixture_id"`
}

// HostPolicyDifference records a host-boundary difference with paired allowed/denied fixtures.
type HostPolicyDifference struct {
	ID             string `json:"id"`
	Feature        string `json:"feature"`
	ExistingRule   string `json:"existing_rule"`
	Trigger        string `json:"trigger"`
	AllowedFixture string `json:"allowed_fixture"`
	DeniedFixture  string `json:"denied_fixture"`
	Owner          string `json:"owner"`
}

// FzfInventory is the frozen machine-readable fzf v0.73.1 compatibility inventory.
type FzfInventory struct {
	SchemaVersion         string                   `json:"schema_version"`
	Command               string                   `json:"command"`
	UpstreamVersion       string                   `json:"upstream_version"`
	UpstreamTagObject     string                   `json:"upstream_tag_object"`
	UpstreamCommit        string                   `json:"upstream_commit"`
	ModuleChecksum        string                   `json:"module_checksum"`
	Flags                 []CompatibilityFlagEntry `json:"flags"`
	Actions               []CompatibilityFlagEntry `json:"actions"`
	EnvironmentVariables  []map[string]any         `json:"environment_variables"`
	HostPolicyDifferences []HostPolicyDifference   `json:"host_policy_differences"`
}

// ReadtagsDSLTerm is one expression term from readtags -H filter|sorter|formatter.
type ReadtagsDSLTerm struct {
	Term         string `json:"term"`
	Description  string `json:"description"`
	Owner        string `json:"owner"`
	UpstreamRef  string `json:"upstream_ref"`
	ComparisonID string `json:"comparison_id"`
	FixtureID    string `json:"fixture_id"`
}

// ReadtagsInventory is the frozen machine-readable readtags v6.2.0 compatibility inventory.
type ReadtagsInventory struct {
	SchemaVersion         string                       `json:"schema_version"`
	Command               string                       `json:"command"`
	UpstreamVersion       string                       `json:"upstream_version"`
	UpstreamTagObject     string                       `json:"upstream_tag_object"`
	UpstreamCommit        string                       `json:"upstream_commit"`
	Options               []CompatibilityFlagEntry     `json:"options"`
	DSLTerms              map[string][]ReadtagsDSLTerm `json:"dsl_terms"`
	HostPolicyDifferences []HostPolicyDifference       `json:"host_policy_differences"`
}

// UpstreamOracleCase is one pinned upstream reference output captured in IS01.
type UpstreamOracleCase struct {
	ID            string   `json:"id"`
	Gate          string   `json:"gate"`
	Source        string   `json:"source"`
	ExerciseKind  string   `json:"exercise_kind,omitempty"`
	Command       string   `json:"command"`
	Argv          []string `json:"argv"`
	PtyKeysHex    string   `json:"pty_keys_hex,omitempty"`
	StdinHex      string   `json:"stdin_hex"`
	StdoutHex     string   `json:"stdout_hex"`
	StdoutFullLen int      `json:"stdout_full_len,omitempty"`
	StdoutSHA256  string   `json:"stdout_sha256"`
	Stderr        string   `json:"stderr"`
	Status        int      `json:"status"`
}

// UpstreamOracleSuite holds the pinned upstream reference suite from IS01.
type UpstreamOracleSuite struct {
	SchemaVersion string               `json:"schema_version"`
	Note          string               `json:"note"`
	Oracles       []UpstreamOracleCase `json:"oracles"`
}

// LoadFzfInventory loads the frozen fzf v0.73.1 compatibility inventory.
func LoadFzfInventory() (FzfInventory, error) {
	raw, err := compatibilityInventoryFS.ReadFile("testdata/compatibility-inventory/fzf-v0.73.1-inventory.json")
	if err != nil {
		return FzfInventory{}, err
	}
	var inv FzfInventory
	if err := json.Unmarshal(raw, &inv); err != nil {
		return FzfInventory{}, err
	}
	return inv, nil
}

// LoadReadtagsInventory loads the frozen readtags v6.2.0 compatibility inventory.
func LoadReadtagsInventory() (ReadtagsInventory, error) {
	raw, err := compatibilityInventoryFS.ReadFile("testdata/compatibility-inventory/readtags-v6.2.0-inventory.json")
	if err != nil {
		return ReadtagsInventory{}, err
	}
	var inv ReadtagsInventory
	if err := json.Unmarshal(raw, &inv); err != nil {
		return ReadtagsInventory{}, err
	}
	return inv, nil
}

// AcceptanceGateEntry records one A01-A14 acceptance gate and its fixture IDs.
type AcceptanceGateEntry struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Owner    string   `json:"owner"`
	Suite    string   `json:"suite"`
	Fixtures []string `json:"fixtures"`
}

// HostFixtureEntry records one host-owned fixture referenced by the matrix or inventories.
type HostFixtureEntry struct {
	ID     string `json:"id"`
	Gate   string `json:"gate"`
	Kind   string `json:"kind"`
	Owner  string `json:"owner"`
	Runner string `json:"runner"`
}

// AuthorityFixtureEntry records concrete paired host-authority inputs, grants,
// expected decision ("admit" or "refuse"), and cleanup expectations.
type AuthorityFixtureEntry struct {
	ID                  string   `json:"id"`
	Gate                string   `json:"gate"`
	Owner               string   `json:"owner"`
	Argv                []string `json:"argv"`
	Grants              []string `json:"grants"`
	ExpectedDecision    string   `json:"expected_decision"`
	ExpectedRefusalCode string   `json:"expected_refusal_code,omitempty"`
	ExpectedCleanup     string   `json:"expected_cleanup"`
}

// AcceptanceMatrix holds the A01-A14 gate-to-fixture mapping frozen in IS01.
type AcceptanceMatrix struct {
	SchemaVersion     string                  `json:"schema_version"`
	Gates             []AcceptanceGateEntry   `json:"gates"`
	HostFixtures      []HostFixtureEntry      `json:"host_fixtures"`
	AuthorityFixtures []AuthorityFixtureEntry `json:"authority_fixtures"`
}

// LoadAcceptanceMatrix loads the frozen A01-A14 acceptance matrix.
func LoadAcceptanceMatrix() (AcceptanceMatrix, error) {
	raw, err := compatibilityInventoryFS.ReadFile("testdata/compatibility-inventory/acceptance-matrix-v1.json")
	if err != nil {
		return AcceptanceMatrix{}, err
	}
	var m AcceptanceMatrix
	if err := json.Unmarshal(raw, &m); err != nil {
		return AcceptanceMatrix{}, err
	}
	return m, nil
}

// ValidateInventoryCoverage enforces referential integrity across fzf/readtags
// inventories, upstream oracles (including exact stdout SHA-256 verification and
// argv flag-spelling checks rejecting unrelated substitutions), and the A01-A14
// acceptance matrix.
func ValidateInventoryCoverage(fzf FzfInventory, rt ReadtagsInventory, oracles UpstreamOracleSuite, matrix AcceptanceMatrix) error {
	knownFixtures := make(map[string]struct{}, len(oracles.Oracles)+len(matrix.HostFixtures))
	oracleByID := make(map[string]UpstreamOracleCase, len(oracles.Oracles))
	for _, o := range oracles.Oracles {
		if o.ID == "" || o.Gate == "" || o.Source != "upstream_oracle" {
			return fmt.Errorf("invalid oracle entry: %+v", o)
		}
		if len(o.StdoutSHA256) != 64 {
			return fmt.Errorf("oracle %s missing 64-hex stdout_sha256", o.ID)
		}
		rawOut, err := hex.DecodeString(o.StdoutHex)
		if err != nil {
			return fmt.Errorf("oracle %s invalid stdout_hex: %w", o.ID, err)
		}
		if o.StdoutFullLen == 0 || o.StdoutFullLen == len(rawOut) {
			sum := sha256.Sum256(rawOut)
			if hex.EncodeToString(sum[:]) != o.StdoutSHA256 {
				return fmt.Errorf("oracle %s stdout_sha256 mismatch: got %s, computed %x", o.ID, o.StdoutSHA256, sum)
			}
		}
		knownFixtures[o.ID] = struct{}{}
		oracleByID[o.ID] = o
	}
	for _, hf := range matrix.HostFixtures {
		if hf.ID == "" || hf.Gate == "" || hf.Runner == "" {
			return fmt.Errorf("invalid host fixture: %+v", hf)
		}
		knownFixtures[hf.ID] = struct{}{}
	}

	authByID := make(map[string]AuthorityFixtureEntry, len(matrix.AuthorityFixtures))
	for _, af := range matrix.AuthorityFixtures {
		if af.ID == "" || af.Gate == "" || len(af.Argv) == 0 || len(af.Grants) == 0 || af.ExpectedCleanup == "" {
			return fmt.Errorf("incomplete authority fixture: %+v", af)
		}
		if af.ExpectedDecision != "admit" && af.ExpectedDecision != "refuse" {
			return fmt.Errorf("authority fixture %s invalid expected_decision %q", af.ID, af.ExpectedDecision)
		}
		if af.ExpectedDecision == "refuse" && af.ExpectedRefusalCode == "" {
			return fmt.Errorf("authority fixture %s refuses without expected_refusal_code", af.ID)
		}
		knownFixtures[af.ID] = struct{}{}
		authByID[af.ID] = af
	}
	requireAuthority := func(owner, fid, wantDecision string) error {
		af, ok := authByID[fid]
		if !ok {
			return fmt.Errorf("%s must reference a concrete authority_fixture, got %q", owner, fid)
		}
		if wantDecision != "" && af.ExpectedDecision != wantDecision {
			return fmt.Errorf("%s fixture %s has decision %q, want %q", owner, fid, af.ExpectedDecision, wantDecision)
		}
		return nil
	}

	requireFixture := func(owner, fid string) error {
		if fid == "" {
			return fmt.Errorf("%s missing fixture_id", owner)
		}
		if _, ok := knownFixtures[fid]; !ok {
			return fmt.Errorf("%s references unknown fixture_id %q", owner, fid)
		}
		return nil
	}

	argvHasSpelling := func(argv, spellings []string) bool {
		for _, a := range argv {
			for _, sp := range spellings {
				if a == sp || strings.HasPrefix(a, sp+"=") {
					return true
				}
			}
		}
		return false
	}

	seenGates := make(map[string]bool, 14)
	for _, g := range matrix.Gates {
		if len(g.Fixtures) == 0 {
			return fmt.Errorf("gate %s has no fixtures", g.ID)
		}
		for _, fid := range g.Fixtures {
			if err := requireFixture("gate:"+g.ID, fid); err != nil {
				return err
			}
		}
		seenGates[g.ID] = true
	}
	for i := 1; i <= 14; i++ {
		gid := fmt.Sprintf("A%02d", i)
		if !seenGates[gid] {
			return fmt.Errorf("acceptance matrix missing required gate %s", gid)
		}
	}

	for _, f := range fzf.Flags {
		o, ok := oracleByID[f.FixtureID]
		if !ok {
			return fmt.Errorf("fzf:%s must reference a pinned upstream oracle, got %q", f.Canonical, f.FixtureID)
		}
		if !argvHasSpelling(o.Argv, f.Spellings) {
			return fmt.Errorf("fzf:%s oracle %s argv %v does not exercise any spelling in %v", f.Canonical, o.ID, o.Argv, f.Spellings)
		}
	}
	if err := validateFzfActionsAndPTY(fzf, oracles, oracleByID); err != nil {
		return err
	}
	for _, p := range fzf.HostPolicyDifferences {
		if err := requireAuthority("fzf-policy:"+p.ID+":allowed", p.AllowedFixture, "admit"); err != nil {
			return err
		}
		wantDenied := "refuse"
		if p.ID == "policy-fzf-ambient-env" {
			wantDenied = "admit" // ambient env is ignored while pure filter still admits
		}
		if err := requireAuthority("fzf-policy:"+p.ID+":denied", p.DeniedFixture, wantDenied); err != nil {
			return err
		}
	}
	for _, opt := range rt.Options {
		if opt.Canonical == "--project-tags" {
			if err := requireFixture("readtags:"+opt.Canonical, opt.FixtureID); err != nil {
				return err
			}
			continue
		}
		o, ok := oracleByID[opt.FixtureID]
		if !ok {
			return fmt.Errorf("readtags:%s must reference a pinned upstream oracle, got %q", opt.Canonical, opt.FixtureID)
		}
		if !argvHasSpelling(o.Argv, opt.Spellings) {
			return fmt.Errorf("readtags:%s oracle %s argv %v does not exercise any spelling in %v", opt.Canonical, o.ID, o.Argv, opt.Spellings)
		}
	}
	for kind, terms := range rt.DSLTerms {
		for _, term := range terms {
			o, ok := oracleByID[term.FixtureID]
			if !ok {
				return fmt.Errorf("readtags-dsl:%s:%s must reference a pinned upstream oracle, got %q", kind, term.Term, term.FixtureID)
			}
			// Verify the oracle expression actually exercises the mapped DSL term.
			joined := strings.Join(o.Argv, " ")
			needle := term.Term
			switch needle {
			case "#/PATTERN/":
				needle = "#/"
			case "#/PATTERN/i":
				needle = "/i"
			}
			if !strings.Contains(joined, needle) {
				return fmt.Errorf("readtags-dsl:%s:%s oracle %s argv %v does not contain term %q", kind, term.Term, o.ID, o.Argv, needle)
			}
		}
	}
	for _, p := range rt.HostPolicyDifferences {
		if err := requireAuthority("readtags-policy:"+p.ID+":allowed", p.AllowedFixture, "admit"); err != nil {
			return err
		}
		if err := requireAuthority("readtags-policy:"+p.ID+":denied", p.DeniedFixture, "refuse"); err != nil {
			return err
		}
	}
	return nil
}

// LoadUpstreamOracles loads the frozen upstream reference oracle cases.
func LoadUpstreamOracles() (UpstreamOracleSuite, error) {
	raw, err := compatibilityInventoryFS.ReadFile("testdata/compatibility-inventory/reference-oracles-v1.json")
	if err != nil {
		return UpstreamOracleSuite{}, err
	}
	var suite UpstreamOracleSuite
	if err := json.Unmarshal(raw, &suite); err != nil {
		return UpstreamOracleSuite{}, err
	}
	return suite, nil
}

func validateFzfActionsAndPTY(fzf FzfInventory, oracles UpstreamOracleSuite, oracleByID map[string]UpstreamOracleCase) error {
	if len(fzf.Actions) < 168 {
		return fmt.Errorf("expected complete fzf action inventory (parseSingleActionList + isExecuteAction), got %d", len(fzf.Actions))
	}
	actionSpellings := make(map[string]struct{}, 180)
	for _, act := range fzf.Actions {
		o, ok := oracleByID[act.FixtureID]
		if !ok {
			return fmt.Errorf("fzf-action:%s must reference a pinned upstream oracle, got %q", act.Canonical, act.FixtureID)
		}
		if o.ExerciseKind != "parse_only" {
			return fmt.Errorf("fzf-action:%s oracle %s must be labeled exercise_kind=parse_only, got %q", act.Canonical, o.ID, o.ExerciseKind)
		}
		joined := strings.Join(o.Argv, " ")
		for _, sp := range act.Spellings {
			actionSpellings[sp] = struct{}{}
			if !strings.Contains(joined, sp) {
				return fmt.Errorf("fzf-action:%s oracle %s argv %v does not exercise spelling %q", act.Canonical, o.ID, o.Argv, sp)
			}
		}
	}
	if len(actionSpellings) != 176 {
		return fmt.Errorf("expected 176 total fzf action spellings across parseSingleActionList and isExecuteAction, got %d", len(actionSpellings))
	}
	ptyInteractiveCount := 0
	for _, o := range oracles.Oracles {
		if o.ExerciseKind == "pty_interactive" {
			if o.PtyKeysHex == "" {
				return fmt.Errorf("pty_interactive oracle %s missing pty_keys_hex", o.ID)
			}
			ptyInteractiveCount++
		}
	}
	if ptyInteractiveCount < 10 {
		return fmt.Errorf("expected at least 10 pty_interactive fzf oracles, got %d", ptyInteractiveCount)
	}
	return nil
}
