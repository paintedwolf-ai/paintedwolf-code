package toolhost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type oracleDisposition string

const (
	dispositionExactReplay       oracleDisposition = "exact_replay"
	dispositionFullDigestReplay  oracleDisposition = "full_digest_replay"
	dispositionHelpContract      oracleDisposition = "help_contract"
	dispositionHostDiagnostic    oracleDisposition = "host_diagnostic"
	dispositionCatalogRefusal    oracleDisposition = "catalog_refusal"
	dispositionEffectRefusal     oracleDisposition = "effect_refusal"
	dispositionParseOnlyVerified oracleDisposition = "parse_only_verified"
	dispositionPTYNonReplayable  oracleDisposition = "pty_non_replayable"
)

type oracleClassification struct {
	Disposition         oracleDisposition
	OwnerLane           string
	ExpectedRefusalCode string
	FixtureKind         string
	NormalizedStderr    string
}

type oracleInventoryIndex struct {
	fzfFlags    map[string]programtest.CompatibilityFlagEntry
	fzfActions  map[string]programtest.CompatibilityFlagEntry
	readtagsOpt map[string]programtest.CompatibilityFlagEntry
	readtagsDSL map[string]programtest.ReadtagsDSLTerm
	gateByID    map[string]programtest.AcceptanceGateEntry
	specsByCmd  map[string]toolcontract.CommandSpecification
}

func loadOracleInventoryIndex(t *testing.T) oracleInventoryIndex {
	t.Helper()
	fzfInv, err := programtest.LoadFzfInventory()
	if err != nil {
		t.Fatalf("LoadFzfInventory: %v", err)
	}
	rtInv, err := programtest.LoadReadtagsInventory()
	if err != nil {
		t.Fatalf("LoadReadtagsInventory: %v", err)
	}
	matrix, err := programtest.LoadAcceptanceMatrix()
	if err != nil {
		t.Fatalf("LoadAcceptanceMatrix: %v", err)
	}
	catalog, err := toolcontract.LanguageV1()
	if err != nil {
		t.Fatalf("toolcontract.LanguageV1: %v", err)
	}
	idx := oracleInventoryIndex{
		fzfFlags:    make(map[string]programtest.CompatibilityFlagEntry, len(fzfInv.Flags)),
		fzfActions:  make(map[string]programtest.CompatibilityFlagEntry, len(fzfInv.Actions)),
		readtagsOpt: make(map[string]programtest.CompatibilityFlagEntry, len(rtInv.Options)),
		readtagsDSL: make(map[string]programtest.ReadtagsDSLTerm),
		gateByID:    make(map[string]programtest.AcceptanceGateEntry),
		specsByCmd:  make(map[string]toolcontract.CommandSpecification, len(catalog.Commands)),
	}
	for _, f := range fzfInv.Flags {
		idx.fzfFlags[f.FixtureID] = f
	}
	for _, a := range fzfInv.Actions {
		idx.fzfActions[a.FixtureID] = a
	}
	for _, o := range rtInv.Options {
		idx.readtagsOpt[o.FixtureID] = o
	}
	for _, terms := range rtInv.DSLTerms {
		for _, term := range terms {
			idx.readtagsDSL[term.FixtureID] = term
		}
	}
	for _, g := range matrix.Gates {
		for _, fid := range g.Fixtures {
			idx.gateByID[fid] = g
		}
	}
	for _, cmd := range catalog.Commands {
		idx.specsByCmd[cmd.Name] = cmd
	}
	return idx
}

func oracleArgvFields(commandName string, argv []string) commandprogram.Fields {
	fields := make(commandprogram.Fields, 0, len(argv)+1)
	fields = append(fields, commandprogram.Field{Value: commandName})
	for _, arg := range argv {
		fields = append(fields, commandprogram.Field{Value: arg})
	}
	return fields
}

// classifyOracleCase derives expected replay disposition, capability boundary,
// and refusal expectations strictly from the frozen inventories and the
// authoritative toolcontract.LanguageV1() command catalog (no bespoke flag
// lists or divergence overrides).
func classifyOracleCase(tc programtest.UpstreamOracleCase, idx oracleInventoryIndex) (oracleClassification, error) {
	owner := oracleOwnerLane(tc, idx)
	if owner == "" {
		return oracleClassification{}, fmt.Errorf("oracle %q (%s) has no inventory or gate owner", tc.ID, tc.Command)
	}

	switch tc.ExerciseKind {
	case "parse_only":
		return oracleClassification{
			Disposition: dispositionParseOnlyVerified,
			OwnerLane:   owner,
		}, nil
	case "pty_interactive":
		return oracleClassification{
			Disposition: dispositionPTYNonReplayable,
			OwnerLane:   owner,
		}, nil
	case "":
	default:
		return oracleClassification{}, fmt.Errorf("oracle %q has unrecognized exercise_kind %q", tc.ID, tc.ExerciseKind)
	}

	fixtureKind := selectOracleFixtureKind(tc)
	spec, ok := idx.specsByCmd[tc.Command]
	if !ok {
		return oracleClassification{}, fmt.Errorf("oracle %q command %q missing from authoritative LanguageV1 catalog", tc.ID, tc.Command)
	}

	// Derive option-catalog refusal directly from the authoritative command
	// contract rather than maintaining bespoke flag lists.
	if _, bindErr := (commandprogram.CatalogBinder{}).Bind(spec, oracleArgvFields(tc.Command, tc.Argv)); bindErr != nil {
		var argvErr *commandprogram.ArgvError
		if !errors.As(bindErr, &argvErr) || argvErr.Code.IsZero() {
			return oracleClassification{}, fmt.Errorf("oracle %q catalog bind error without code: %w", tc.ID, bindErr)
		}
		return oracleClassification{
			Disposition:         dispositionCatalogRefusal,
			OwnerLane:           owner,
			ExpectedRefusalCode: argvErr.Code.String(),
			FixtureKind:         fixtureKind,
		}, nil
	}

	// Derive fzf effect-mode refusal from the authoritative invocation classifier.
	if tc.Command == "fzf" {
		argv := append([]string{tc.Command}, tc.Argv...)
		classified, clsErr := commandmode.ClassifyFzfInvocation(argv, map[string]string{}, nil, true)
		if clsErr == nil && classified.Known && classified.Mode == commandmode.FzfModeEffect {
			return oracleClassification{
				Disposition:         dispositionEffectRefusal,
				OwnerLane:           owner,
				ExpectedRefusalCode: "COMMAND_EFFECT_NOT_ALLOWED",
				FixtureKind:         fixtureKind,
			}, nil
		}
	}

	// External command help contracts: native emits concise product help rather
	// than upstream man/help prose.
	if slices.Contains(tc.Argv, "--help") {
		return oracleClassification{
			Disposition: dispositionHelpContract,
			OwnerLane:   owner,
			FixtureKind: fixtureKind,
		}, nil
	}

	// Host-dependent version or binary-path-prefixed diagnostics.
	if tc.Command == "fzf" && slices.Contains(tc.Argv, "--version") {
		return oracleClassification{
			Disposition: dispositionHostDiagnostic,
			OwnerLane:   owner,
			FixtureKind: fixtureKind,
		}, nil
	}
	if normErr, isHostPrefixed := normalizeRecordedBinaryPrefix(tc.Command, tc.Stderr); isHostPrefixed {
		return oracleClassification{
			Disposition:      dispositionHostDiagnostic,
			OwnerLane:        owner,
			FixtureKind:      fixtureKind,
			NormalizedStderr: normErr,
		}, nil
	}

	stdoutBytes, err := hex.DecodeString(tc.StdoutHex)
	if err != nil {
		return oracleClassification{}, fmt.Errorf("decode stdout_hex for %q: %w", tc.ID, err)
	}
	if tc.StdoutFullLen > 0 && len(stdoutBytes) < tc.StdoutFullLen {
		return oracleClassification{
			Disposition: dispositionFullDigestReplay,
			OwnerLane:   owner,
			FixtureKind: fixtureKind,
		}, nil
	}

	return oracleClassification{
		Disposition: dispositionExactReplay,
		OwnerLane:   owner,
		FixtureKind: fixtureKind,
	}, nil
}

func normalizeRecordedBinaryPrefix(cmd, stderr string) (string, bool) {
	marker := "/bin/" + cmd + ":"
	if !strings.HasPrefix(stderr, "/tmp/") {
		return "", false
	}
	idx := strings.Index(stderr, marker)
	if idx < 0 {
		return "", false
	}
	return cmd + ":" + stderr[idx+len(marker):], true
}

func oracleOwnerLane(tc programtest.UpstreamOracleCase, idx oracleInventoryIndex) string {
	if f, ok := idx.fzfFlags[tc.ID]; ok {
		return fmt.Sprintf("%s/%s", f.Owner, tc.Gate)
	}
	if a, ok := idx.fzfActions[tc.ID]; ok {
		return fmt.Sprintf("%s/%s", a.Owner, tc.Gate)
	}
	if o, ok := idx.readtagsOpt[tc.ID]; ok {
		return fmt.Sprintf("%s/%s", o.Owner, tc.Gate)
	}
	if d, ok := idx.readtagsDSL[tc.ID]; ok {
		return fmt.Sprintf("%s/%s", d.Owner, tc.Gate)
	}
	if g, ok := idx.gateByID[tc.ID]; ok {
		return fmt.Sprintf("%s/%s", g.Owner, g.ID)
	}
	if tc.Command == "fzf" && tc.Gate != "" {
		return fmt.Sprintf("IS04/%s", tc.Gate)
	}
	return ""
}

func selectOracleFixtureKind(tc programtest.UpstreamOracleCase) string {
	switch {
	case tc.Command == "readtags" && tc.ID == "readtags-missing-implicit":
		return "no_tags"
	case tc.Command == "readtags" && strings.HasPrefix(tc.ID, "oracle-readtags-dsl-"):
		return "reference_tags"
	case tc.Command == "readtags" && strings.HasPrefix(tc.ID, "oracle-readtags-"):
		return "two_tags"
	case tc.Command == "readtags":
		return "three_tags"
	default:
		return "reference_tags"
	}
}

func verifyParseOnlyOracleCase(tc programtest.UpstreamOracleCase, idx oracleInventoryIndex) error {
	spec, ok := idx.specsByCmd[tc.Command]
	if !ok {
		return fmt.Errorf("%s: command %q missing from LanguageV1 catalog", tc.ID, tc.Command)
	}
	if _, err := (commandprogram.CatalogBinder{}).Bind(spec, oracleArgvFields(tc.Command, tc.Argv)); err != nil {
		return fmt.Errorf("%s: CatalogBinder.Bind(%v) failed: %w", tc.ID, tc.Argv, err)
	}
	if tc.Command == "fzf" {
		argv := append([]string{tc.Command}, tc.Argv...)
		classified, err := commandmode.ClassifyFzfInvocation(argv, map[string]string{}, nil, true)
		if err != nil {
			return fmt.Errorf("%s: ClassifyFzfInvocation(%v) failed: %w", tc.ID, tc.Argv, err)
		}
		if !classified.Known {
			return fmt.Errorf("%s: ClassifyFzfInvocation(%v) returned Known=false", tc.ID, tc.Argv)
		}
		switch classified.Mode {
		case commandmode.FzfModeReadOnly, commandmode.FzfModeInteractive, commandmode.FzfModeEffect:
		default:
			return fmt.Errorf("%s: unexpected fzf mode %q", tc.ID, classified.Mode)
		}
	}
	return nil
}

func verifyOracleReplayOutcome(tc programtest.UpstreamOracleCase, cls oracleClassification, got command.ProgramOutcome) error {
	switch cls.Disposition {
	case dispositionCatalogRefusal, dispositionEffectRefusal:
		if got.Refusal == nil {
			return fmt.Errorf("%s: expected structured refusal %s, got status=%d stdout=%q stderr=%q",
				tc.ID, cls.ExpectedRefusalCode, got.Status, got.Stdout, got.Stderr)
		}
		if got.Refusal.Code != cls.ExpectedRefusalCode {
			return fmt.Errorf("%s: refusal code=%s, want %s", tc.ID, got.Refusal.Code, cls.ExpectedRefusalCode)
		}
		if got.Stdout != "" {
			return fmt.Errorf("%s: refused invocation emitted stdout=%q", tc.ID, got.Stdout)
		}
		return nil

	case dispositionHelpContract:
		if got.Refusal != nil {
			return fmt.Errorf("%s: unexpected refusal %s", tc.ID, got.Refusal.Code)
		}
		if got.Status != tc.Status {
			return fmt.Errorf("%s: help status=%d, want %d", tc.ID, got.Status, tc.Status)
		}
		if got.Stderr != tc.Stderr {
			return fmt.Errorf("%s: help stderr=%q, want %q", tc.ID, got.Stderr, tc.Stderr)
		}
		if len(strings.TrimSpace(got.Stdout)) == 0 {
			return fmt.Errorf("%s: help stdout is empty", tc.ID)
		}
		return nil

	case dispositionHostDiagnostic:
		if got.Refusal != nil {
			return fmt.Errorf("%s: unexpected refusal %s", tc.ID, got.Refusal.Code)
		}
		if got.Status != tc.Status {
			return fmt.Errorf("%s: status=%d, want %d", tc.ID, got.Status, tc.Status)
		}
		if tc.Command == "fzf" && slices.Contains(tc.Argv, "--version") {
			if got.Stderr != tc.Stderr {
				return fmt.Errorf("%s: stderr=%q, want %q", tc.ID, got.Stderr, tc.Stderr)
			}
			if !strings.HasPrefix(strings.TrimSpace(got.Stdout), "0.73") {
				return fmt.Errorf("%s: version stdout=%q does not match pinned 0.73 line", tc.ID, got.Stdout)
			}
			return nil
		}
		wantStdout, err := hex.DecodeString(tc.StdoutHex)
		if err != nil {
			return fmt.Errorf("%s: decode stdout_hex: %w", tc.ID, err)
		}
		if got.Stdout != string(wantStdout) {
			return fmt.Errorf("%s: stdout=%q, want %q", tc.ID, got.Stdout, string(wantStdout))
		}
		if tc.Status != 0 {
			if len(strings.TrimSpace(got.Stderr)) == 0 {
				return fmt.Errorf("%s: expected non-empty diagnostic on stderr for status=%d", tc.ID, tc.Status)
			}
			if strings.HasPrefix(cls.NormalizedStderr, "readtags: cannot open tag file:") && got.Stderr != cls.NormalizedStderr {
				return fmt.Errorf("%s: stderr=%q, want %q", tc.ID, got.Stderr, cls.NormalizedStderr)
			}
			return nil
		}
		if got.Stderr != cls.NormalizedStderr {
			return fmt.Errorf("%s: normalized stderr=%q, want %q", tc.ID, got.Stderr, cls.NormalizedStderr)
		}
		return nil

	case dispositionFullDigestReplay:
		if got.Refusal != nil {
			return fmt.Errorf("%s: unexpected refusal %s", tc.ID, got.Refusal.Code)
		}
		if got.Status != tc.Status {
			return fmt.Errorf("%s: status=%d, want %d", tc.ID, got.Status, tc.Status)
		}
		if got.Stderr != tc.Stderr {
			return fmt.Errorf("%s: stderr=%q, want %q", tc.ID, got.Stderr, tc.Stderr)
		}
		if len(got.Stdout) != tc.StdoutFullLen {
			return fmt.Errorf("%s: stdout len=%d, want %d", tc.ID, len(got.Stdout), tc.StdoutFullLen)
		}
		sum := sha256.Sum256([]byte(got.Stdout))
		gotSHA := hex.EncodeToString(sum[:])
		if gotSHA != tc.StdoutSHA256 {
			return fmt.Errorf("%s: stdout sha256=%s, want %s", tc.ID, gotSHA, tc.StdoutSHA256)
		}
		return nil

	case dispositionExactReplay:
		if got.Refusal != nil {
			return fmt.Errorf("%s: unexpected refusal %s", tc.ID, got.Refusal.Code)
		}
		wantStdout, err := hex.DecodeString(tc.StdoutHex)
		if err != nil {
			return fmt.Errorf("%s: decode stdout_hex: %w", tc.ID, err)
		}
		if got.Status != tc.Status {
			return fmt.Errorf("%s: status=%d, want %d (stderr=%q)", tc.ID, got.Status, tc.Status, got.Stderr)
		}
		if got.Stdout != string(wantStdout) {
			return fmt.Errorf("%s: stdout mismatch: got %q want %q", tc.ID, got.Stdout, string(wantStdout))
		}
		if got.Stderr != tc.Stderr {
			return fmt.Errorf("%s: stderr mismatch: got %q want %q", tc.ID, got.Stderr, tc.Stderr)
		}
		if tc.StdoutSHA256 != "" {
			sum := sha256.Sum256([]byte(got.Stdout))
			if gotSHA := hex.EncodeToString(sum[:]); gotSHA != tc.StdoutSHA256 {
				return fmt.Errorf("%s: stdout sha256=%s, want %s", tc.ID, gotSHA, tc.StdoutSHA256)
			}
		}
		return nil

	default:
		return fmt.Errorf("%s: unexpected replay disposition %q", tc.ID, cls.Disposition)
	}
}

func verifyOracleAccounting(total, replayed, parseOnly, pty int) error {
	if total <= 0 {
		return fmt.Errorf("oracle suite is empty")
	}
	if replayed+parseOnly+pty != total {
		return fmt.Errorf("accounting mismatch: replayed=%d parseOnly=%d pty=%d total=%d", replayed, parseOnly, pty, total)
	}
	if replayed == 0 || parseOnly == 0 || pty == 0 {
		return fmt.Errorf("expected nonzero coverage in each category: replayed=%d parseOnly=%d pty=%d", replayed, parseOnly, pty)
	}
	return nil
}

type oracleReplayFixtures struct {
	envs map[string]*pipeSemanticsEnv
}

func newOracleReplayFixtures(t *testing.T, suite programtest.UpstreamOracleSuite) *oracleReplayFixtures {
	t.Helper()
	refTags, err := programtest.LoadReferenceTagsFile()
	if err != nil {
		t.Fatalf("LoadReferenceTagsFile: %v", err)
	}

	var pseudoRaw string
	for _, c := range suite.Oracles {
		if c.ID == "readtags-pseudo-D" {
			b, err := hex.DecodeString(c.StdoutHex)
			if err != nil {
				t.Fatalf("decode readtags-pseudo-D: %v", err)
			}
			pseudoRaw = string(b)
			break
		}
	}
	if pseudoRaw == "" {
		t.Fatal("readtags-pseudo-D not found in upstream oracle suite")
	}
	twoTagPseudo := strings.Replace(pseudoRaw, "/T/tmpyuwgbhxg/", "/T/tmp8t0p0q1g/", 1)
	twoTags := twoTagPseudo +
		"SearchSocket\tdemo.c\t/^int SearchSocket(void) {return 2;}$/;\"\tkind:f\ttyperef:typename:int\tline:2\n" +
		"SearchSource\tdemo.c\t/^int SearchSource(void) {return 1;}$/;\"\tkind:f\ttyperef:typename:int\tline:1\n"
	threeTags := pseudoRaw +
		"HelperFunc\tother.c\t/^int HelperFunc(void) {return 3;}$/;\"\tkind:f\ttyperef:typename:int\tline:1\n" +
		"SearchSocket\tdemo.c\t/^int SearchSocket(void) {return 2;}$/;\"\tkind:f\ttyperef:typename:int\tline:2\n" +
		"SearchSource\tdemo.c\t/^int SearchSource(void) {return 1;}$/;\"\tkind:f\ttyperef:typename:int\tline:1\n"

	setupEnv := func(tagsContent []byte, withRGFiles bool) *pipeSemanticsEnv {
		env := newPipeSemanticsEnv(t)
		if err := os.WriteFile(filepath.Join(env.Dir, ".oracle_empty.opts"), nil, 0o600); err != nil {
			t.Fatalf("write empty opts file: %v", err)
		}
		if tagsContent != nil {
			if err := os.WriteFile(filepath.Join(env.Dir, "tags"), tagsContent, 0o600); err != nil {
				t.Fatalf("write tags: %v", err)
			}
		}
		if withRGFiles {
			if err := os.WriteFile(filepath.Join(env.Dir, "demo.c"), []byte("int SearchSource(void) {return 1;}\n"), 0o600); err != nil {
				t.Fatalf("write demo.c: %v", err)
			}
			if err := os.WriteFile(filepath.Join(env.Dir, "other.c"), []byte("int HelperFunc(void) {return 3;}\n"), 0o600); err != nil {
				t.Fatalf("write other.c: %v", err)
			}
		}
		return env
	}

	return &oracleReplayFixtures{
		envs: map[string]*pipeSemanticsEnv{
			"reference_tags": setupEnv(refTags, true),
			"two_tags":       setupEnv([]byte(twoTags), false),
			"three_tags":     setupEnv([]byte(threeTags), false),
			"no_tags":        setupEnv(nil, false),
		},
	}
}

func runOracleScript(t *testing.T, env *pipeSemanticsEnv, script string) command.ProgramOutcome {
	t.Helper()
	out, err := env.Call(t, t.Context(), script)
	if err != nil {
		t.Fatalf("env.Call(%q): %v", script, err)
	}
	return decodePipeOutcome(t, out)
}

func (f *oracleReplayFixtures) run(t *testing.T, tc programtest.UpstreamOracleCase, fixtureKind string, replayEnv map[string]string) command.ProgramOutcome {
	t.Helper()
	env := f.envs[fixtureKind]
	if env == nil {
		t.Fatalf("unknown fixture kind %q for %s", fixtureKind, tc.ID)
	}
	stdinBytes, err := hex.DecodeString(tc.StdinHex)
	if err != nil {
		t.Fatalf("decode stdin_hex for %s: %v", tc.ID, err)
	}
	script := buildOracleReplayScript(t, env.Dir, tc, stdinBytes, replayEnv)
	return runOracleScript(t, env, script)
}

func buildOracleReplayScript(t *testing.T, workspace string, tc programtest.UpstreamOracleCase, stdinBytes []byte, replayEnv map[string]string) string {
	t.Helper()
	var b strings.Builder
	keys := make([]string, 0, len(replayEnv))
	for k := range replayEnv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := replayEnv[k]
		if k == "FZF_DEFAULT_OPTS_FILE" && v == "/dev/null" {
			v = ".oracle_empty.opts"
		}
		fmt.Fprintf(&b, "%s=%s ", k, oracleShellQuote(v))
	}
	b.WriteString(tc.Command)
	for _, arg := range tc.Argv {
		b.WriteByte(' ')
		b.WriteString(oracleShellQuote(arg))
	}
	if len(stdinBytes) > 0 {
		stdinPath := filepath.Join(workspace, ".oracle_stdin.bin")
		if err := os.WriteFile(stdinPath, stdinBytes, 0o600); err != nil {
			t.Fatalf("write stdin fixture for %s: %v", tc.ID, err)
		}
		b.WriteString(" < '.oracle_stdin.bin'")
	}
	return b.String()
}

func oracleShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestUpstreamOracleDifferentialReplay(t *testing.T) {
	// Prove no external oracle executable is used anywhere during native replay.
	t.Setenv("PATH", "")

	suite, err := programtest.LoadUpstreamOracles()
	if err != nil {
		t.Fatalf("LoadUpstreamOracles: %v", err)
	}
	for _, tool := range []string{"fzf", "readtags", "rg"} {
		if _, ok := suite.Versions[tool]; !ok {
			t.Fatalf("version manifest missing entry for %q", tool)
		}
	}
	if suite.ReplayEnv["LC_ALL"] != "C" {
		t.Fatalf("expected recorded LC_ALL=C, got %q", suite.ReplayEnv["LC_ALL"])
	}
	if suite.ReferenceTagsFile != "reference.tags" {
		t.Fatalf("expected reference_tags_file=reference.tags, got %q", suite.ReferenceTagsFile)
	}

	idx := loadOracleInventoryIndex(t)
	fixtures := newOracleReplayFixtures(t, suite)

	seen := make(map[string]bool, len(suite.Oracles))
	counts := make(map[oracleDisposition]int)
	replayed := 0
	parseOnly := 0
	pty := 0

	for _, tc := range suite.Oracles {
		if seen[tc.ID] {
			t.Fatalf("duplicate oracle record ID %q", tc.ID)
		}
		seen[tc.ID] = true

		cls, err := classifyOracleCase(tc, idx)
		if err != nil {
			t.Fatalf("classify %s: %v", tc.ID, err)
		}
		counts[cls.Disposition]++

		switch cls.Disposition {
		case dispositionParseOnlyVerified:
			if err := verifyParseOnlyOracleCase(tc, idx); err != nil {
				t.Errorf("%v", err)
			}
			parseOnly++
		case dispositionPTYNonReplayable:
			pty++
		default:
			res := fixtures.run(t, tc, cls.FixtureKind, suite.ReplayEnv)
			if err := verifyOracleReplayOutcome(tc, cls, res); err != nil {
				t.Errorf("%v", err)
			}
			replayed++
		}
	}

	if err := verifyOracleAccounting(len(suite.Oracles), replayed, parseOnly, pty); err != nil {
		t.Fatalf("account for every record: %v", err)
	}

	t.Logf("Upstream oracle replay verified %d/%d records (replayed=%d parse_only_verified=%d pty=%d | exact=%d full_digest=%d help=%d host_diag=%d catalog_refusal=%d effect_refusal=%d)",
		replayed+parseOnly+pty, len(suite.Oracles), replayed, parseOnly, pty,
		counts[dispositionExactReplay], counts[dispositionFullDigestReplay],
		counts[dispositionHelpContract], counts[dispositionHostDiagnostic],
		counts[dispositionCatalogRefusal], counts[dispositionEffectRefusal])
}

func TestUpstreamOracleOptionFileSemantics(t *testing.T) {
	t.Setenv("PATH", "")

	suite, err := programtest.LoadUpstreamOracles()
	if err != nil {
		t.Fatalf("LoadUpstreamOracles: %v", err)
	}
	var basic programtest.UpstreamOracleCase
	for _, c := range suite.Oracles {
		if c.ID == "fzf-basic-filter" {
			basic = c
			break
		}
	}
	if basic.ID == "" {
		t.Fatal("fzf-basic-filter not found in upstream oracle suite")
	}
	stdinBytes, err := hex.DecodeString(basic.StdinHex)
	if err != nil {
		t.Fatalf("decode stdin: %v", err)
	}
	wantStdout, err := hex.DecodeString(basic.StdoutHex)
	if err != nil {
		t.Fatalf("decode stdout: %v", err)
	}

	env := newPipeSemanticsEnv(t)
	if err := os.WriteFile(filepath.Join(env.Dir, "empty.opts"), nil, 0o600); err != nil {
		t.Fatalf("write empty.opts: %v", err)
	}
	if err := os.WriteFile(filepath.Join(env.Dir, ".oracle_stdin.bin"), stdinBytes, 0o600); err != nil {
		t.Fatalf("write stdin: %v", err)
	}

	// 1. Authorized empty option file succeeds and matches oracle output.
	emptyScript := buildOracleReplayScript(t, env.Dir, basic, stdinBytes, map[string]string{
		"FZF_DEFAULT_OPTS":      "",
		"FZF_DEFAULT_OPTS_FILE": "empty.opts",
		"LC_ALL":                "C",
	})
	emptyRes := runOracleScript(t, env, emptyScript)
	if emptyRes.Refusal != nil || emptyRes.Status != basic.Status || emptyRes.Stdout != string(wantStdout) {
		t.Fatalf("empty option file: got refusal=%v status=%d stdout=%q, want status=%d stdout=%q",
			emptyRes.Refusal, emptyRes.Status, emptyRes.Stdout, basic.Status, string(wantStdout))
	}

	// 2. Absent option file refuses with READ_PATH_NOT_FOUND rather than falling back.
	absentScript := buildOracleReplayScript(t, env.Dir, basic, stdinBytes, map[string]string{
		"FZF_DEFAULT_OPTS":      "",
		"FZF_DEFAULT_OPTS_FILE": "missing.opts",
		"LC_ALL":                "C",
	})
	absentRes := runOracleScript(t, env, absentScript)
	if absentRes.Refusal == nil || absentRes.Refusal.Code != "READ_PATH_NOT_FOUND" || absentRes.Stdout != "" {
		t.Fatalf("absent option file must refuse with READ_PATH_NOT_FOUND: got %+v", absentRes)
	}

	// 3. Outside-workspace option file (/dev/null) is refused at host authority boundary.
	outsideRes := runOracleScript(t, env, "FZF_DEFAULT_OPTS='' FZF_DEFAULT_OPTS_FILE='/dev/null' LC_ALL='C' fzf '-f' 'crsbr' < '.oracle_stdin.bin'")
	if outsideRes.Refusal == nil || outsideRes.Stdout != "" {
		t.Fatalf("outside-workspace option file must be refused, got %+v", outsideRes)
	}
}

func TestUpstreamOracleDifferentialReplayDetectsMutations(t *testing.T) {
	t.Setenv("PATH", "")

	suite, err := programtest.LoadUpstreamOracles()
	if err != nil {
		t.Fatalf("LoadUpstreamOracles: %v", err)
	}
	idx := loadOracleInventoryIndex(t)
	fixtures := newOracleReplayFixtures(t, suite)

	byID := make(map[string]programtest.UpstreamOracleCase, len(suite.Oracles))
	for _, c := range suite.Oracles {
		byID[c.ID] = c
	}

	// 1. Exact replay case: mutating stdout, stderr, status, or injecting refusal must fail.
	exactTC := byID["fzf-basic-filter"]
	exactCls, err := classifyOracleCase(exactTC, idx)
	if err != nil {
		t.Fatalf("classify exactTC: %v", err)
	}
	exactGot := fixtures.run(t, exactTC, exactCls.FixtureKind, suite.ReplayEnv)
	if err := verifyOracleReplayOutcome(exactTC, exactCls, exactGot); err != nil {
		t.Fatalf("baseline exactTC should pass: %v", err)
	}
	mutStdout := exactGot
	mutStdout.Stdout += "x"
	if err := verifyOracleReplayOutcome(exactTC, exactCls, mutStdout); err == nil {
		t.Fatal("mutated stdout must fail verification")
	}
	mutStderr := exactGot
	mutStderr.Stderr = "unexpected diagnostic\n"
	if err := verifyOracleReplayOutcome(exactTC, exactCls, mutStderr); err == nil {
		t.Fatal("mutated stderr must fail verification")
	}
	mutStatus := exactGot
	mutStatus.Status = exactGot.Status + 1
	if err := verifyOracleReplayOutcome(exactTC, exactCls, mutStatus); err == nil {
		t.Fatal("mutated status must fail verification")
	}
	mutUnexpectedRefusal := exactGot
	mutUnexpectedRefusal.Refusal = &command.ProgramRefusal{Code: "COMMAND_OPTION_UNSUPPORTED"}
	if err := verifyOracleReplayOutcome(exactTC, exactCls, mutUnexpectedRefusal); err == nil {
		t.Fatal("unexpected refusal on exact replay case must fail verification")
	}

	// 2. Full-digest truncated-stdout case: mutating a byte past the 256-byte prefix must fail.
	digestTC := byID["oracle-readtags-list-pseudo-tags"]
	digestCls, err := classifyOracleCase(digestTC, idx)
	if err != nil {
		t.Fatalf("classify digestTC: %v", err)
	}
	digestGot := fixtures.run(t, digestTC, digestCls.FixtureKind, suite.ReplayEnv)
	if err := verifyOracleReplayOutcome(digestTC, digestCls, digestGot); err != nil {
		t.Fatalf("baseline digestTC should pass: %v", err)
	}
	raw := []byte(digestGot.Stdout)
	if len(raw) <= 300 {
		t.Fatalf("expected pseudo-tags output > 300 bytes, got %d", len(raw))
	}
	raw[len(raw)-2] ^= 0x01
	mutTail := digestGot
	mutTail.Stdout = string(raw)
	if !bytes.Equal([]byte(digestGot.Stdout[:256]), []byte(mutTail.Stdout[:256])) {
		t.Fatal("mutation should preserve 256-byte prefix to prove full digest check")
	}
	if err := verifyOracleReplayOutcome(digestTC, digestCls, mutTail); err == nil {
		t.Fatal("mutated tail past 256-byte prefix must fail full-digest verification")
	}

	// 3. Structured refusal case: wrong refusal code must fail.
	refusalTC := byID["oracle-fzf-history"]
	refusalCls, err := classifyOracleCase(refusalTC, idx)
	if err != nil {
		t.Fatalf("classify refusalTC: %v", err)
	}
	refusalGot := fixtures.run(t, refusalTC, refusalCls.FixtureKind, suite.ReplayEnv)
	if err := verifyOracleReplayOutcome(refusalTC, refusalCls, refusalGot); err != nil {
		t.Fatalf("baseline refusalTC should pass: %v", err)
	}
	mutRefusal := refusalGot
	mutRefusal.Refusal = &command.ProgramRefusal{Code: "WRONG_CODE"}
	if err := verifyOracleReplayOutcome(refusalTC, refusalCls, mutRefusal); err == nil {
		t.Fatal("mutated refusal code must fail verification")
	}

	// 4. Missing comparison control: accounting must fail if any record is skipped or omitted.
	if err := verifyOracleAccounting(len(suite.Oracles), 1, 1, 1); err == nil {
		t.Fatal("incomplete oracle accounting must fail verification")
	}
}
