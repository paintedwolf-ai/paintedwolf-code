package preflight

import (
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/dotversion"
	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/ocrengine"
	"github.com/lycaon/lycaon/internal/platformfloor"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/userpath"
)

// diskSpaceFloorBytes is the free-space level below which the app warns. Below
// this, scanner extraction, browser profiles, and the store all start failing in
// ways that look like unrelated bugs.
const diskSpaceFloorBytes = 2 << 30 // 2 GiB

// ---------------------------------------------------------------------------
// os_version
// ---------------------------------------------------------------------------

type osVersionProbe struct{}

func (osVersionProbe) ID() string { return "os_version" }

// Run compares the OS version with the host floor, then the C library on hosts
// that have a glibc floor. The first non-ok verdict wins.
func (osVersionProbe) Run(_ context.Context, env Env) Result {
	if env.OSProductVer != nil {
		if res := compareHostFloor(osComponent, env.OSProductVer, platformfloor.HostOSMin()); res.Status != StatusOK {
			return res
		}
	}
	if env.LibcVersion != nil {
		return compareHostFloor("glibc", env.LibcVersion, platformfloor.LinuxGlibcMin())
	}
	return Result{Status: StatusOK}
}

// compareHostFloor turns one host version reading into a floor verdict.
func compareHostFloor(component string, read func() (string, error), want string) Result {
	got, err := read()
	if err != nil || strings.TrimSpace(got) == "" {
		// An unreadable version is not evidence the host is too old.
		return Result{Status: StatusDegraded, Code: CodeOSBelowFloor, Detail: map[string]string{
			"reason":    ReasonOSUnreadable,
			"component": component,
		}}
	}
	cmp, err := dotversion.Compare(got, want)
	if err != nil {
		return Result{Status: StatusOK}
	}
	if cmp < 0 {
		// Stamped explicitly: the catalog resolves this code's tier by exact match
		// on `reason`.
		return Result{Status: StatusBlocked, Code: CodeOSBelowFloor, Detail: map[string]string{
			"reason":    ReasonOSBelowFloor,
			"component": component,
			"want":      want,
			"got":       got,
		}}
	}
	return Result{Status: StatusOK}
}

// kernelRelease keeps the leading dotted numeric fields of a uname release, so
// "6.2.0-39-generic" compares as "6.2.0".
func kernelRelease(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	end := strings.IndexFunc(raw, func(r rune) bool { return r != '.' && (r < '0' || r > '9') })
	if end >= 0 {
		raw = raw[:end]
	}
	raw = strings.Trim(raw, ".")
	if _, err := dotversion.Compare(raw, raw); err != nil {
		return "", fmt.Errorf("kernel release %q has no numeric version: %w", raw, err)
	}
	return raw, nil
}

// glibcVersionFromELF reads the highest GLIBC_x.y symbol version the C library
// defines. The ELF version table is a structured fact; no --version prose.
func glibcVersionFromELF(path string) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	versions, err := f.DynamicVersions()
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(versions))
	for _, v := range versions {
		names = append(names, v.Name)
	}
	best, ok := highestGlibcVersion(names)
	if !ok {
		return "", fmt.Errorf("%s defines no GLIBC_ symbol version", path)
	}
	return best, nil
}

// highestGlibcVersion picks the highest numeric GLIBC_x.y among version names.
func highestGlibcVersion(names []string) (string, bool) {
	var best string
	for _, name := range names {
		candidate, ok := strings.CutPrefix(name, "GLIBC_")
		if !ok {
			continue
		}
		if _, err := dotversion.Compare(candidate, candidate); err != nil {
			continue
		}
		if cmp, _ := dotversion.Compare(candidate, best); best == "" || cmp > 0 {
			best = candidate
		}
	}
	return best, best != ""
}

// ---------------------------------------------------------------------------
// config_dir
// ---------------------------------------------------------------------------

type configDirProbe struct{}

func (configDirProbe) ID() string { return "config_dir" }

func (configDirProbe) Run(_ context.Context, env Env) Result {
	if strings.TrimSpace(env.ConfigDir) == "" {
		return Result{Status: StatusBlocked, Code: CodeConfigDirUnwritable, Detail: map[string]string{
			"reason": "unresolved",
		}}
	}
	if err := os.MkdirAll(env.ConfigDir, 0o700); err != nil {
		if res, ok := env.fileLimitError(err); ok {
			return res
		}
		return Result{Status: StatusBlocked, Code: CodeConfigDirUnwritable, Detail: map[string]string{
			"reason": "mkdir",
		}}
	}

	// Writability is proven by writing, not by reading a mode bit: an ACL or a
	// read-only mount does not show up in the permission bits.
	file, err := os.CreateTemp(env.ConfigDir, ".preflight-write-*")
	if err == nil {
		_, writeErr := file.WriteString("ok")
		closeErr := file.Close()
		removeErr := os.Remove(file.Name())
		err = errors.Join(writeErr, closeErr, removeErr)
	}
	if err != nil {
		if result, ok := env.fileLimitError(err); ok {
			return result
		}
		return Result{Status: StatusBlocked, Code: CodeConfigDirUnwritable, Detail: map[string]string{"reason": "write"}}
	}
	if env.descriptors != nil {
		env.descriptors.NoteSuccessfulOpen()
		state := env.descriptors.Snapshot()
		result := Result{Status: StatusOK, Detail: map[string]string{}}
		if state.NearLimit || state.Cause != descriptors.NoLimit {
			result = fileLimitVerdict(state.Cause)
		}
		result.Detail["descriptor_sample_available"] = strconv.FormatBool(state.Sampled)
		result.Detail["descriptor_policy_capacity"] = strconv.Itoa(state.Capacity)
		result.Detail["descriptor_reserved"] = strconv.Itoa(state.Reserved)
		result.Detail["descriptor_pressure"] = strconv.FormatBool(state.Pressure)
		if spill := state.Spill; spill.Ceiling > 0 {
			result.Detail["catalog_spill_allocated_bytes"] = strconv.FormatInt(spill.Allocated, 10)
			result.Detail["catalog_spill_reserved_bytes"] = strconv.FormatInt(spill.Reserved, 10)
			result.Detail["catalog_spill_reusable_bytes"] = strconv.FormatInt(spill.Reusable, 10)
			result.Detail["catalog_spill_capacity_bytes"] = strconv.FormatInt(spill.Ceiling, 10)
			result.Detail["catalog_spill_pressure"] = strconv.FormatBool(spill.Pressure)
		}
		if state.Sampled {
			result.Detail["descriptor_measured"] = strconv.Itoa(state.Measured)
			result.Detail["descriptor_sample_time"] = state.SampleTime.UTC().Format(time.RFC3339Nano)
		}
		return result
	}
	return Result{Status: StatusOK}
}

// hostFileLimitResult reports the descriptor-exhaustion verdict when err is the
// engine (EMFILE) or the machine (ENFILE) out of descriptors. Every file-opening
// probe routes its error here first instead of blaming its own subject.
func hostFileLimitResult(err error) (Result, bool) {
	kind := descriptors.Classify(err)
	if kind == descriptors.NoLimit {
		return Result{}, false
	}
	return fileLimitVerdict(kind), true
}

func (e Env) fileLimitError(err error) (Result, bool) {
	if e.descriptors != nil {
		e.descriptors.NoteError(err)
	}
	return hostFileLimitResult(err)
}

func fileLimitVerdict(kind descriptors.Limit) Result {
	reason := ReasonFileLimitProcess
	if kind == descriptors.SystemLimit {
		reason = ReasonFileLimitSystem
	}
	return Result{Status: StatusBlocked, Code: CodeHostFileLimitReached, Detail: map[string]string{"reason": reason}}
}

// ---------------------------------------------------------------------------
// disk_space
// ---------------------------------------------------------------------------

type diskSpaceProbe struct{}

func (diskSpaceProbe) ID() string { return "disk_space" }

func (diskSpaceProbe) Run(_ context.Context, env Env) Result {
	if env.FreeBytes == nil {
		return Result{Status: StatusOK}
	}
	free, err := env.FreeBytes(env.ConfigDir)
	if err != nil {
		// Never block on an unreadable statfs.
		return Result{Status: StatusOK}
	}
	if free < diskSpaceFloorBytes {
		return Result{Status: StatusDegraded, Code: CodeDiskSpaceLow, Detail: map[string]string{
			"free_mb": strconv.FormatUint(free/(1<<20), 10),
		}}
	}
	return Result{Status: StatusOK}
}

// ---------------------------------------------------------------------------
// command_path
// ---------------------------------------------------------------------------

type commandPathProbe struct{}

func (commandPathProbe) ID() string { return "command_path" }

func (commandPathProbe) Run(_ context.Context, env Env) Result {
	if env.UserPathSource == "" || env.UserPathSource == userpath.SourceProbe || env.UserPathSource == userpath.SourceConfigured {
		return Result{Status: StatusOK}
	}
	detail := map[string]string{"source": string(env.UserPathSource)}
	if env.UserPathFailure != userpath.FailureNone {
		detail["reason"] = string(env.UserPathFailure)
	}
	return Result{Status: StatusDegraded, Code: CodeCommandPathLimited, Detail: detail}
}

// ---------------------------------------------------------------------------
// startup_recovery
// ---------------------------------------------------------------------------

type recoveryProbe struct{}

func (recoveryProbe) ID() string { return "startup_recovery" }

func (recoveryProbe) Run(ctx context.Context, env Env) Result {
	if env.UnsettledRecovery == nil {
		return Result{Status: StatusOK}
	}
	left := env.UnsettledRecovery(ctx)
	if len(left.Items) == 0 && len(left.Recoveries) == 0 {
		return Result{Status: StatusOK}
	}
	var ids, names []string
	for _, item := range left.Items {
		ids = append(ids, item.ID)
		if !slices.Contains(names, item.Name) {
			names = append(names, item.Name)
		}
	}
	detail, shown := make(map[string]string), make(map[string]string)
	listSome(detail, "items", ids)
	listSome(detail, "recoveries", left.Recoveries)
	listSome(shown, "items", names)
	return Result{Status: StatusDegraded, Code: CodeRecoveryUnsettled, Detail: detail, Names: shown}
}

// listSome puts the first entries under key and the number of the others under more_<key>.
func listSome(values map[string]string, key string, entries []string) {
	const shown = 5
	values[key] = strings.Join(entries[:min(shown, len(entries))], ", ")
	values["more_"+key] = ""
	if more := len(entries) - shown; more > 0 {
		values["more_"+key] = strconv.Itoa(more)
	}
}

// ---------------------------------------------------------------------------
// git_engine
// ---------------------------------------------------------------------------

type gitEngineProbe struct{}

func (gitEngineProbe) ID() string { return "git_engine" }

// Run asserts the bundled git toolchain resolves and matches the pin. Green on
// a machine with no host git — the probe never consults PATH.
func (gitEngineProbe) Run(_ context.Context, env Env) Result {
	var err error
	if env.ResolveGitEngine != nil {
		err = env.ResolveGitEngine()
	} else {
		_, err = gitengine.BinaryPath()
	}
	if err != nil {
		detail := map[string]string{}
		var ue *gitengine.UnavailableError
		if errors.As(err, &ue) {
			detail["reason"] = ue.Reason
			if ue.Expected != "" {
				detail["expected"] = ue.Expected
			}
			if ue.Found != "" {
				detail["found"] = ue.Found
			}
		}
		return Result{Status: StatusDegraded, Code: policycode.GitEngineUnavailable.String(), Detail: detail}
	}
	return Result{Status: StatusOK}
}

// ---------------------------------------------------------------------------
// scanner_engine
// ---------------------------------------------------------------------------

type scannerEngineProbe struct{}

func (scannerEngineProbe) ID() string { return "scanner_engine" }

func (scannerEngineProbe) Run(_ context.Context, env Env) Result {
	if env.ResolveScanner == nil {
		return Result{Status: StatusOK}
	}
	_, reason, err := env.ResolveScanner()
	if err == nil {
		return Result{Status: StatusOK}
	}
	if res, ok := env.fileLimitError(err); ok {
		return res
	}
	if reason == "" {
		reason = "not_found"
	}
	return Result{Status: StatusDegraded, Code: CodeScannerEngineUnavailable, Detail: map[string]string{
		"reason": reason,
	}}
}

// ---------------------------------------------------------------------------
// browser_engine
// ---------------------------------------------------------------------------

type browserEngineProbe struct{}

func (browserEngineProbe) ID() string { return "browser_engine" }

// Run exercises the same live launch/page/screenshot path as the visual tools.
func (browserEngineProbe) Run(ctx context.Context, env Env) Result {
	if env.CheckBrowser == nil {
		return Result{Status: StatusOK}
	}
	reason, err := env.CheckBrowser(ctx)
	if err == nil {
		return Result{Status: StatusOK}
	}
	if reason == "" {
		reason = ReasonBrowserUnusable
	}
	return Result{Status: StatusDegraded, Code: policycode.BrowserEngineUnavailable.String(), Detail: map[string]string{
		"reason": string(reason),
	}}
}

// ---------------------------------------------------------------------------
// decision_engine
// ---------------------------------------------------------------------------

type decisionEngineProbe struct{}

func (decisionEngineProbe) ID() string { return "decision_engine" }

// Run reports whether the local decision engine can answer. Without it every
// ranking site keeps its lexical order and every turn decision falls back, so
// the app works; the probe degrades rather than blocks.
func (decisionEngineProbe) Run(ctx context.Context, env Env) Result {
	if env.CheckDecisionEngine == nil {
		return Result{Status: StatusOK}
	}
	reason := env.CheckDecisionEngine(ctx)
	if reason == "" {
		return Result{Status: StatusOK}
	}
	return Result{Status: StatusDegraded, Code: CodeDecisionEngineUnavailable, Detail: map[string]string{
		"reason": string(reason),
	}}
}

// ---------------------------------------------------------------------------
// ocr_engine
// ---------------------------------------------------------------------------

// ocrEngineProbe asks available whether this device can recognize text.
type ocrEngineProbe struct {
	available func() error
}

func (ocrEngineProbe) ID() string { return "ocr_engine" }

// Run reports whether images can be read for credentials before a model sees
// them. Without a recognizer every raster asks before it is sent, so the app
// works; the probe degrades rather than blocks.
func (p ocrEngineProbe) Run(context.Context, Env) Result {
	err := p.available()
	if err == nil {
		return Result{Status: StatusOK}
	}
	detail := map[string]string{"reason": ocrengine.ReasonMissing}
	var ue *ocrengine.UnavailableError
	if errors.As(err, &ue) {
		detail["reason"] = ue.Reason
		if ue.Path != "" {
			// The payload name identifies the file without exposing the install path.
			detail["payload"] = filepath.Base(ue.Path)
		}
	}
	return Result{Status: StatusDegraded, Code: CodeOCREngineUnavailable, Detail: detail}
}

// ---------------------------------------------------------------------------
// provider_configured
// ---------------------------------------------------------------------------

type providerConfiguredProbe struct{}

func (providerConfiguredProbe) ID() string { return "provider_configured" }

// Run reports whether the host can take a turn: every assigned role needs a
// configured provider, not merely some provider. An unwired callback degrades.
func (providerConfiguredProbe) Run(_ context.Context, env Env) Result {
	if env.ProviderCount == nil || env.MissingRoleProviders == nil {
		return Result{
			Status: StatusDegraded,
			Code:   CodeNoProviderConfigured,
			Detail: map[string]string{"reason": "probe_unwired"},
		}
	}
	if env.ProviderCount() == 0 {
		return Result{Status: StatusDegraded, Code: CodeNoProviderConfigured}
	}
	if missing := env.MissingRoleProviders(); len(missing) > 0 {
		return Result{Status: StatusDegraded, Code: CodeNoProviderConfigured, Detail: missing}
	}
	return Result{Status: StatusOK}
}

// ---------------------------------------------------------------------------
// lite_slot
// ---------------------------------------------------------------------------

type liteSlotProbe struct{}

func (liteSlotProbe) ID() string { return ProbeLiteSlot }

// Run reports observed lite-slot health; configuration belongs to
// provider_configured. An unwired callback is ok: nothing observed is not down.
func (liteSlotProbe) Run(_ context.Context, env Env) Result {
	if env.LiteSlotUnavailable == nil {
		return Result{Status: StatusOK}
	}
	down, detail := env.LiteSlotUnavailable()
	if !down {
		return Result{Status: StatusOK}
	}
	return Result{Status: StatusDegraded, Code: CodeLiteUnavailable, Detail: detail}
}

// RedactPath renders a path for user-facing preflight output without the raw
// $HOME prefix. It is the one redactor for everything this package emits,
// including the stop-screen report.
func RedactPath(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if p == "" || p == "." {
		return p
	}
	if p == string(filepath.Separator) {
		return "filesystem root"
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		home = filepath.Clean(home)
		if p == home {
			return "home directory"
		}
		sep := string(filepath.Separator)
		if strings.HasPrefix(p, home+sep) {
			return "~/" + filepath.ToSlash(strings.TrimPrefix(p, home+sep))
		}
	}
	return filepath.ToSlash(p)
}
