package packboard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/toolchain"
)

const (
	toolchainProbeBudget = 2 * time.Second
	// Concurrent focus refreshes share the same background child-process budget.
	toolchainProcessLimit  = 4
	toolchainResultTTL     = time.Hour
	toolchainRetryInterval = time.Minute
	// Without a language focus, the report names the first few toolchains by priority.
	unfocusedToolchainLimit = 4
)

// toolchainHost is how a probe finds and runs binaries; tests replace it.
type toolchainHost struct {
	pathValue func() string
	lookPath  func(name, pathValue string) (string, error)
	version   func(ctx context.Context, binary string, args []string) (string, error)
}

var defaultToolchainHost = toolchainHost{
	pathValue: exec.EffectivePathValue,
	lookPath:  exec.LookPathIn,
	version: func(ctx context.Context, binary string, args []string) (string, error) {
		out, _, err := exec.Run(ctx, binary, args, exec.ExecOpts{
			Launch:         exec.HostLaunch("toolchain_version_probe"),
			MaxOutputBytes: 4096,
		})
		return string(out), err
	},
}

type toolchainAnswer struct {
	version string
	due     time.Time
	backoff time.Duration
}

type toolchainResult struct {
	answers  []toolchainAnswer
	inflight bool
}

// toolchainProbes caches answers per resolved PATH and language focus.
type toolchainProbes struct {
	host      toolchainHost
	catalog   []toolchain.Toolchain
	processes *semaphore.Weighted
	mu        sync.Mutex
	results   map[string]toolchainResult
	wg        sync.WaitGroup
}

func newToolchainProbes(host toolchainHost) *toolchainProbes {
	return &toolchainProbes{
		host:      host,
		catalog:   toolchain.All(),
		processes: semaphore.NewWeighted(toolchainProcessLimit),
		results:   map[string]toolchainResult{},
	}
}

var sharedToolchainProbes = newToolchainProbes(defaultToolchainHost)

// Toolchains returns cached toolchain versions and refreshes due candidates asynchronously.
func Toolchains(ctx context.Context, languages []string) []string {
	return sharedToolchainProbes.toolchains(ctx, languages)
}

func (p *toolchainProbes) toolchains(ctx context.Context, languages []string) []string {
	focus := normalizeLanguages(languages)
	pathValue := p.host.pathValue()
	key := pathHash(pathValue) + ":" + strings.Join(focus, ",")
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()
	result := p.results[key]
	if result.answers == nil {
		result.answers = make([]toolchainAnswer, len(p.catalog))
	}
	var due []int
	var versions []string
	for i, answer := range result.answers {
		if len(focus) != 0 && !slices.ContainsFunc(p.catalog[i].Languages, func(language string) bool { return slices.Contains(focus, language) }) {
			continue
		}
		if !result.inflight && !now.Before(answer.due) {
			due = append(due, i)
		}
		if answer.version != "" && (len(focus) != 0 || len(versions) < unfocusedToolchainLimit) {
			versions = append(versions, answer.version)
		}
	}
	if len(due) != 0 {
		result.inflight = true
		p.results[key] = result
		p.wg.Go(func() {
			p.refresh(context.WithoutCancel(ctx), key, pathValue, slices.Clone(result.answers), due)
		})
	}
	return versions
}

func (p *toolchainProbes) refresh(parent context.Context, key, pathValue string, answers []toolchainAnswer, due []int) {
	// Give one full catalog refresh time for bounded waves of version commands.
	waves := (len(knownToolchains) + toolchainProcessLimit - 1) / toolchainProcessLimit
	ctx, cancel := context.WithTimeout(parent, time.Duration(waves)*toolchainProbeBudget)
	defer cancel()
	var wg sync.WaitGroup
	for _, i := range due {
		wg.Go(func() {
			answers[i] = p.probe(ctx, pathValue, p.catalog[i].VersionProbe, answers[i].backoff)
		})
	}
	wg.Wait()
	// Start retry windows when this refresh publishes its answers. Earlier waves
	// may finish before the last process exits.
	published := time.Now()
	for _, i := range due {
		if delay := answers[i].backoff; delay > 0 {
			answers[i].due = published.Add(delay)
		}
	}

	p.mu.Lock()
	p.results[key] = toolchainResult{answers: answers}
	p.mu.Unlock()
}

func (p *toolchainProbes) probe(ctx context.Context, pathValue string, probe toolchain.Probe, previousBackoff time.Duration) toolchainAnswer {
	binary, err := p.host.lookPath(probe.Executable, pathValue)
	if err != nil {
		return toolchainAnswer{due: time.Now().Add(toolchainResultTTL)}
	}
	var output string
	if err = p.processes.Acquire(ctx, 1); err == nil {
		defer p.processes.Release(1)
		probeCtx, cancel := context.WithTimeout(ctx, toolchainProbeBudget)
		defer cancel()
		output, err = p.host.version(probeCtx, binary, probe.Args)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, exec.ErrTimeout) {
		backoff := min(toolchainResultTTL, max(toolchainRetryInterval, previousBackoff*2))
		return toolchainAnswer{due: time.Now().Add(backoff), backoff: backoff}
	}
	return toolchainAnswer{version: probe.Version(output), due: time.Now().Add(toolchainResultTTL)}
}

// normalizeLanguages lowercases repository languages to the grammar names
// toolchains declare.
func normalizeLanguages(languages []string) []string {
	set := make(map[string]bool, len(languages))
	for _, language := range languages {
		if normalized := strings.ToLower(strings.TrimSpace(language)); normalized != "" {
			set[normalized] = true
		}
	}
	out := make([]string, 0, len(set))
	for language := range set {
		out = append(out, language)
	}
	sort.Strings(out)
	return out
}

func pathHash(path string) string {
	h := sha256.Sum256([]byte(path))
	return hex.EncodeToString(h[:8])
}
