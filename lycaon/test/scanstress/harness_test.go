//go:build scanstress

// Package scanstress checks scanner resources, cancellation, and host shutdown.
package scanstress

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// procRow is one line of the host process table.
type procRow struct {
	PID       int
	PPID      int
	PGID      int
	RSSKiB    int
	StartTime string
	Command   string
}

// processTable snapshots every process visible to this user.
func processTable(t *testing.T) map[int]procRow {
	t.Helper()
	rows, err := snapshotProcessTable()
	testutil.FailErr(t, "ps", err)
	return rows
}

func snapshotProcessTable() (map[int]procRow, error) {
	cmd := exec.Command("ps", "-axo", "pid=,ppid=,pgid=,rss=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseProcessTable(string(out)), nil
}

func parseProcessTable(out string) map[int]procRow {
	rows := make(map[int]procRow, 512)
	scanner := bufio.NewScanner(strings.NewReader(out))
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 7 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		rss, err4 := strconv.Atoi(fields[3])
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
			continue
		}
		startTime, command, ok := splitLstartAndCommand(fields[4:])
		if !ok {
			continue
		}
		rows[pid] = procRow{
			PID:       pid,
			PPID:      ppid,
			PGID:      pgid,
			RSSKiB:    rss,
			StartTime: startTime,
			Command:   command,
		}
	}
	return rows
}

func splitLstartAndCommand(rest []string) (startTime, command string, ok bool) {
	for _, spec := range []struct {
		tokens int
		layout string
	}{
		{tokens: 5, layout: "Mon Jan 2 15:04:05 2006"},
		{tokens: 5, layout: "Mon 2 Jan 15:04:05 2006"},
		{tokens: 2, layout: "2006-01-02 15:04:05"},
	} {
		if len(rest) <= spec.tokens {
			continue
		}
		candidate := strings.Join(rest[:spec.tokens], " ")
		if _, err := time.Parse(spec.layout, candidate); err == nil {
			return candidate, strings.Join(rest[spec.tokens:], " "), true
		}
	}
	return "", "", false
}

type engineIdentity struct {
	StartTime string
	Command   string
}

var (
	seenEnginesMu sync.Mutex
	seenEngines   = map[int]engineIdentity{}
)

func recordEngineProcesses(rows []procRow) {
	seenEnginesMu.Lock()
	defer seenEnginesMu.Unlock()
	for _, row := range rows {
		if row.StartTime != "" {
			seenEngines[row.PID] = engineIdentity{StartTime: row.StartTime, Command: row.Command}
		}
	}
}

func survivingSeenEngines(table map[int]procRow) []procRow {
	seenEnginesMu.Lock()
	defer seenEnginesMu.Unlock()
	var alive []procRow
	for pid, id := range seenEngines {
		if row, ok := table[pid]; ok && row.StartTime == id.StartTime && row.Command == id.Command {
			alive = append(alive, row)
		} else {
			delete(seenEngines, pid)
		}
	}
	return alive
}

// descendants returns every process reachable from root through parent links.
// Only processes this test started can appear; no other agent's tree is read
// for action.
func descendants(table map[int]procRow, root int) []procRow {
	children := make(map[int][]procRow, len(table))
	for _, row := range table {
		children[row.PPID] = append(children[row.PPID], row)
	}
	var out []procRow
	queue := []int{root}
	seen := map[int]bool{root: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		for _, child := range children[pid] {
			if seen[child.PID] {
				continue
			}
			seen[child.PID] = true
			out = append(out, child)
			queue = append(queue, child.PID)
		}
	}
	return out
}

// engineProcesses filters a descendant list to the scanner's own processes.
// The command text is diagnostic only; membership is established by the
// parent-link walk above.
func engineProcesses(rows []procRow) []procRow {
	var out []procRow
	for _, row := range rows {
		if strings.Contains(row.Command, "opengrep") || strings.Contains(row.Command, "sandbox-exec") {
			out = append(out, row)
		}
	}
	return out
}

// treeSample is one observation of this process and everything under it.
type treeSample struct {
	At            time.Time
	Processes     int
	Runs          int
	EngineProcs   int
	AggregateRSS  int // KiB, self + descendants
	SelfRSS       int
	DistinctPGIDs int
}

// observer samples the process tree until stopped.
type observer struct {
	t        *testing.T
	mu       sync.Mutex
	samples  []treeSample
	runDirs  map[string]bool
	err      error
	stopOnce sync.Once
	stop     chan struct{}
	done     chan struct{}
}

func startObserver(t *testing.T, interval time.Duration) *observer {
	t.Helper()
	o := &observer{t: t, runDirs: map[string]bool{}, stop: make(chan struct{}), done: make(chan struct{})}
	t.Cleanup(o.stopAndWait)
	self := os.Getpid()
	go func() {
		defer close(o.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			table, err := snapshotProcessTable()
			if err != nil {
				o.mu.Lock()
				o.err = err
				o.mu.Unlock()
				return
			}
			kids := descendants(table, self)
			sample := treeSample{At: time.Now(), Processes: len(kids), SelfRSS: table[self].RSSKiB}
			sample.AggregateRSS = table[self].RSSKiB
			pgids := map[int]bool{}
			for _, row := range kids {
				sample.AggregateRSS += row.RSSKiB
				pgids[row.PGID] = true
			}
			dirs := runDirsFromRows(kids)
			sample.Runs = len(dirs)
			engines := engineProcesses(kids)
			recordEngineProcesses(engines)
			sample.EngineProcs = len(engines)
			sample.DistinctPGIDs = len(pgids)
			o.mu.Lock()
			o.samples = append(o.samples, sample)
			for _, dir := range dirs {
				o.runDirs[dir] = true
			}
			o.mu.Unlock()
			select {
			case <-o.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return o
}

func (o *observer) stopAndWait() {
	o.stopOnce.Do(func() { close(o.stop) })
	<-o.done
}

func (o *observer) finish() []treeSample {
	o.stopAndWait()
	o.mu.Lock()
	err := o.err
	samples := append([]treeSample(nil), o.samples...)
	o.mu.Unlock()
	if err != nil {
		o.t.Fatalf("observer ps: %v", err)
	}
	return samples
}

// seenRunDirs returns every engine run directory this observer attributed to
// the current process while sampling.
func (o *observer) seenRunDirs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]string, 0, len(o.runDirs))
	for dir := range o.runDirs {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

func peak(samples []treeSample) treeSample {
	var best treeSample
	for _, s := range samples {
		if s.AggregateRSS > best.AggregateRSS {
			best = s
		}
	}
	return best
}

func peakProcs(samples []treeSample) int {
	best := 0
	for _, s := range samples {
		if s.Processes > best {
			best = s.Processes
		}
	}
	return best
}

// awaitNoEngineProcesses waits for every engine descendant of this process to
// leave the process table, returning the time it took and what survived.
// awaitNoEngineProcesses returns how long the engines took to go, for the report.
func awaitNoEngineProcesses(t *testing.T) time.Duration {
	t.Helper()
	start := time.Now()
	testutil.WaitFor(t, "every engine process below the test exits", func() bool {
		table := processTable(t)
		current := engineProcesses(descendants(table, os.Getpid()))
		recordEngineProcesses(current)
		return len(current) == 0 && len(survivingSeenEngines(table)) == 0
	})
	return time.Since(start)
}

// scannerArgsFromRow returns the opengrep subcommand arguments when row is the
// actual opengrep scan process, rejecting unrelated commands and wrapped
// non-scanners that merely carry "opengrep" or "scan" as arguments.
func scannerArgsFromRow(row procRow) ([]string, bool) {
	fields := strings.Fields(row.Command)
	if len(fields) < 2 || filepath.Base(fields[0]) != "opengrep" || fields[1] != "scan" {
		return nil, false
	}
	return fields[1:], true
}

// runDirsFromRows returns the engine run directories named by the given
// processes. The driver launches opengrep scan with --output <runDir>/report.json
// where <runDir> is a confine.ActionWorkspace under action-work/action-*, so
// argv names the exact directory that scan owns while discriminating opengrep
// from unrelated processes that may also use action workspaces. Attribution
// comes from the parent-link walk that produced these rows; the command and
// flag only locate the path.
func runDirsFromRows(rows []procRow) []string {
	seen := map[string]bool{}
	for _, row := range rows {
		fields, ok := scannerArgsFromRow(row)
		if !ok {
			continue
		}
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] != "--output" {
				continue
			}
			outPath := fields[i+1]
			if filepath.Base(outPath) != "report.json" {
				continue
			}
			dir := filepath.Dir(outPath)
			if filepath.Base(filepath.Dir(dir)) == "action-work" && strings.HasPrefix(filepath.Base(dir), "action-") {
				seen[dir] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	sort.Strings(out)
	return out
}

func TestRunDirsFromRows(t *testing.T) {
	rows := []procRow{
		{PID: 10, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/action-work/action-bbb/report.json --jobs 2"},
		{PID: 11, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/action-work/action-bbb/report.json --jobs 2"},
		{PID: 12, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/action-work/action-aaa/report.json --jobs 2"},
		{PID: 13, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/action-work/action-ccc/other.json --jobs 2"},
		{PID: 14, Command: "/path/to/opengrep scan --json --output /tmp/paintedwolf-opengrep-123/report.json --jobs 2"},
		{PID: 15, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/other-dir/action-ddd/report.json --jobs 2"},
		{PID: 16, Command: "/path/to/opengrep scan --json --output /Users/m1/.config/paintedwolf/action-work/notaction-eee/report.json --jobs 2"},
		{PID: 17, Command: "/path/to/opengrep scan --output"},
		{PID: 18, Command: "/usr/bin/curl --output /Users/m1/.config/paintedwolf/action-work/action-fff/report.json https://example.invalid"},
		{PID: 19, Command: "/usr/bin/sandbox-exec -p (version 1) /bin/sh -c tool --output /Users/m1/.config/paintedwolf/action-work/action-ggg/report.json"},
		{PID: 20, Command: "/usr/bin/curl https://example.invalid/opengrep --output /Users/m1/.config/paintedwolf/action-work/action-hhh/report.json"},
		{PID: 21, Command: "/usr/bin/sandbox-exec -p (version 1) /usr/bin/curl https://example.invalid/opengrep --config /tmp/opengrep --output /Users/m1/.config/paintedwolf/action-work/action-iii/report.json"},
		{PID: 22, Command: "/path/to/opengrep --version --output /Users/m1/.config/paintedwolf/action-work/action-jjj/report.json"},
		{PID: 23, Command: "/usr/bin/sandbox-exec -f /tmp/p.sb /bin/echo opengrep scan --output /Users/m1/.config/paintedwolf/action-work/action-kkk/report.json"},
	}
	got := runDirsFromRows(rows)
	want := []string{
		"/Users/m1/.config/paintedwolf/action-work/action-aaa",
		"/Users/m1/.config/paintedwolf/action-work/action-bbb",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("runDirsFromRows() = %v, want %v", got, want)
	}
}

func TestParseProcessTableHandlesLstartLayouts(t *testing.T) {
	raw := strings.Join([]string{
		"  101    1  101  4096 Wed Apr  5 09:30:01 2026 /path/to/opengrep scan --json",
		"  102  101  101  8192 Wed Apr 15 09:30:01 2026 /usr/bin/sandbox-exec -p v1 /path/to/opengrep scan",
		"  103    1  103  2048 Wed 15 Apr 09:30:01 2026 /path/to/opengrep scan --jobs 2",
		"  104    1  104  1024 2026-04-15 09:30:01 /path/to/opengrep scan --iso",
		"  bad    1  105   512 Wed Apr 15 09:30:01 2026 /ignored",
		"  106    1  106   512 not a valid lstart /ignored",
	}, "\n")

	table := parseProcessTable(raw)
	if len(table) != 4 {
		t.Fatalf("parsed %d rows, want 4: %+v", len(table), table)
	}
	want := map[int]procRow{
		101: {PID: 101, PPID: 1, PGID: 101, RSSKiB: 4096, StartTime: "Wed Apr 5 09:30:01 2026", Command: "/path/to/opengrep scan --json"},
		102: {PID: 102, PPID: 101, PGID: 101, RSSKiB: 8192, StartTime: "Wed Apr 15 09:30:01 2026", Command: "/usr/bin/sandbox-exec -p v1 /path/to/opengrep scan"},
		103: {PID: 103, PPID: 1, PGID: 103, RSSKiB: 2048, StartTime: "Wed 15 Apr 09:30:01 2026", Command: "/path/to/opengrep scan --jobs 2"},
		104: {PID: 104, PPID: 1, PGID: 104, RSSKiB: 1024, StartTime: "2026-04-15 09:30:01", Command: "/path/to/opengrep scan --iso"},
	}
	for pid, wantRow := range want {
		if gotRow := table[pid]; gotRow != wantRow {
			t.Errorf("row[%d] = %+v, want %+v", pid, gotRow, wantRow)
		}
	}
}

func TestSurvivingSeenEnginesDistinguishesSameSecondPIDReuse(t *testing.T) {
	seenEnginesMu.Lock()
	prev := seenEngines
	seenEngines = map[int]engineIdentity{}
	seenEnginesMu.Unlock()
	t.Cleanup(func() {
		seenEnginesMu.Lock()
		seenEngines = prev
		seenEnginesMu.Unlock()
	})

	engine := procRow{PID: 9001, StartTime: "Wed Apr 15 09:30:01 2026", Command: "/path/to/opengrep scan --json"}
	recordEngineProcesses([]procRow{engine})

	if alive := survivingSeenEngines(map[int]procRow{9001: engine}); len(alive) != 1 || alive[0] != engine {
		t.Fatalf("same engine = %+v, want %+v", alive, engine)
	}
	reused := procRow{PID: 9001, StartTime: "Wed Apr 15 09:30:01 2026", Command: "/usr/bin/other-tool"}
	if alive := survivingSeenEngines(map[int]procRow{9001: reused}); len(alive) != 0 {
		t.Fatalf("same-second PID reuse treated as surviving engine: %+v", alive)
	}
}

func TestObserverCleanupJoinsGoroutine(t *testing.T) {
	var obs *observer
	t.Run("subtest", func(t *testing.T) {
		obs = startObserver(t, 10*time.Millisecond)
	})
	select {
	case <-obs.done:
	default:
		t.Fatal("observer goroutine was not joined by t.Cleanup")
	}
}

// awaitEngineWorking waits until an engine below root has written to its log,
// so an interrupt meets an engine at work rather than one still starting.
func awaitEngineWorking(t *testing.T, root int) string {
	t.Helper()
	var workingDir string
	testutil.WaitFor(t, "the engine writes its log", func() bool {
		for _, dir := range runDirsFromRows(descendants(processTable(t), root)) {
			if info, err := os.Stat(filepath.Join(dir, "semgrep.log")); err == nil && info.Size() > 0 {
				workingDir = dir
				return true
			}
		}
		return false
	})
	return workingDir
}

// survivingDirs reports which of the given paths still exist.
func survivingDirs(t *testing.T, paths []string) []string {
	t.Helper()
	var out []string
	for _, path := range paths {
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		testutil.FailErr(t, "inspect scanner workspace "+path, err)
		out = append(out, path)
	}
	return out
}

// loadAverage reports the host one-minute load, so a latency number carries the
// contention it was measured under. Other agents share this machine.
func loadAverage(t *testing.T) float64 {
	t.Helper()
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return -1
	}
	fields := strings.Fields(strings.Trim(strings.TrimSpace(string(out)), "{}"))
	if len(fields) == 0 {
		return -1
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return -1
	}
	return v
}

func dirBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		// A scanner may remove its own temporary files while the tree is
		// measured; anything else is a measurement that cannot be trusted.
		if path != root && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	testutil.FailErr(t, "measure "+root, err)
	return total
}

func reportf(t *testing.T, format string, args ...any) {
	t.Helper()
	line := fmt.Sprintf(format, args...)
	t.Log(line)
	if path := os.Getenv("SCANSTRESS_REPORT"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer func() { _ = f.Close() }()
		_, _ = fmt.Fprintf(f, "%s | %s\n", t.Name(), line)
	}
}
