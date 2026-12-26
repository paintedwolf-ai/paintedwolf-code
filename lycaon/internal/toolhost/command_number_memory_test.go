//go:build darwin || linux

package toolhost

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// numberMark stands for the number in a program of this rule.
const numberMark = "NUMBER"

// numberPrograms are the numbers a command reads out of an operand: a set, a
// format, a script, a pattern or a word of the command language itself. The
// numbers of options come from the catalog.
var numberPrograms = []string{
	"printf a | tr a '[b*NUMBER]'",
	"printf a | tr '[a*NUMBER]b' '[c*NUMBER]d'",
	"printf a | tr -d '[a*NUMBER]'",
	"printf a | tr -cs '[a*NUMBER]' '[b*]'",
	"printf '%NUMBERs' a",
	"printf '%-NUMBERd' 1",
	"printf '%0NUMBERx' 1",
	"printf '%.NUMBERs' a",
	"printf '%.NUMBERd' 1",
	"printf '%.NUMBERf' 1",
	"printf '%#.NUMBERg' 1",
	"date '+%NUMBERY'",
	"date '+%_NUMBERA'",
	"date '+%NUMBERN'",
	"seq NUMBER NUMBER",
	"seq 1eNUMBER 1eNUMBER",
	"seq -f '%NUMBERg' 1",
	"seq -f '%.NUMBERf' 1",
	"seq -w 1 NUMBER 2",
	"printf 'a b\\n' | awk '{ NF = NUMBER }'",
	"printf 'a b\\n' | awk '{ $NUMBER = 1 }'",
	"printf 'a b\\n' | awk '{ printf \"%NUMBERd\", 1 }'",
	"printf 'a b\\n' | awk '{ printf \"%*d\", NUMBER, 1 }'",
	"printf 'a b\\n' | awk '{ print substr($0, 1, NUMBER) }'",
	"printf 'a\\n' | sed -n 'NUMBERp'",
	"printf 'a\\n' | sed 's/a/b/NUMBER'",
	"printf 'a\\n' | sed -n '1~NUMBERp'",
	"printf 'a\\n' | sed -n 'l NUMBER'",
	"printf 'a\\n' | grep -E 'a{NUMBER}'",
	"printf 'a\\n' | cut -c 1-NUMBER",
	`jq -n '"x" * NUMBER'`,
	`jq -n '.[NUMBER] = 1 | length'`,
	`jq -n '[range(NUMBER)] | length'`,
	`jq -n '[limit(NUMBER; repeat(1))] | length'`,
	`jq -n 'reduce range(NUMBER) as $i (""; . + "x") | length'`,
	`jq -n '[splits("x"; null)?, ("x" * NUMBER | explode)] | length'`,
	`jq -n '[1, 2] | .[0:NUMBER] = [3] | .[-NUMBER:]'`,
	`jq -n '0 | strftime("%NUMBERd")'`,
	`jq -n '[[1]] | flatten(NUMBER)'`,
	`printf '1' | jq 'pow(10; NUMBER)'`,
	`printf '1' | jq --arg n NUMBER '"x" * ($n | tonumber)'`,
	`printf 'a: [1]\n' | yq '.a[NUMBER]'`,
	`printf 'a: [1]\n' | yq '.a[NUMBER] = 2'`,
	`printf 'a: [1]\n' | yq '.b.c[NUMBER].d = 2'`,
	`yq -n '"x" * NUMBER'`,
	`yq -n '["x" * 100000 * NUMBER] | join("y")'`,
	`printf 'a: [1]\n' | yq '.a | flatten(NUMBER)'`,
	"x=abc; echo \"${x:0:NUMBER}\"",
	"echo {1..NUMBER}",
	"stat -f '%NUMBERz' .",
	"stat -f '%.NUMBERz' .",
	"printf 'a b\\n' | join -o 1.NUMBER - /dev/null",
}

var (
	digitRun       = regexp.MustCompile(`[0-9]+`)
	conversionMark = regexp.MustCompile(`%`)
)

// numberForms are a sample value's spellings with a chosen number: one for
// the numbers it already has, and for a format, its width and precision.
func numberForms(role, sample string) []string {
	var forms []string
	if digitRun.MatchString(sample) {
		forms = append(forms, digitRun.ReplaceAllString(sample, numberMark))
	}
	if strings.Contains(role, "format") && strings.Contains(sample, "%") {
		forms = append(forms, conversionMark.ReplaceAllString(sample, "%"+numberMark), conversionMark.ReplaceAllString(sample, "%."+numberMark))
	}
	return forms
}

type catalogNumberExample struct {
	Program string                     `json:"program"`
	Setup   map[string]json.RawMessage `json:"setup"`
}

func (e catalogNumberExample) seed(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "list the fixture", err)
	for _, entry := range entries {
		testutil.FailErr(t, "clear the fixture", os.RemoveAll(filepath.Join(dir, entry.Name())))
	}
	for name, raw := range e.Setup {
		path := filepath.Join(dir, name)
		testutil.FailErr(t, "prepare "+name, os.MkdirAll(filepath.Dir(path), 0o755))
		var content string
		if json.Unmarshal(raw, &content) == nil {
			testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(content), 0o644))
			continue
		}
		var entry struct {
			Symlink   string `json:"symlink"`
			Directory bool   `json:"directory"`
		}
		testutil.FailErr(t, "decode setup "+name, json.Unmarshal(raw, &entry))
		if entry.Directory {
			testutil.FailErr(t, "make "+name, os.MkdirAll(path, 0o755))
		} else if entry.Symlink != "" {
			testutil.FailErr(t, "link "+name, os.Symlink(entry.Symlink, path))
		}
	}
}

// No command takes memory in the size of a number from its arguments without
// reserving it first. Every option of the catalog that takes a number, and
// every operand language that holds one, runs with a small number and with
// very large ones: what the larger number allocates beyond the small one is
// covered by the program's reservations.
func TestCommandsReserveWhatANumberAsksFor(t *testing.T) {
	catalog, err := toolcontract.ReadOnlyLanguageV1()
	testutil.FailErr(t, "read the catalog", err)
	f := newPerfFixture(t, nil)
	var memory *toolcontract.ProgramMemory
	evaluate := f.Runtime.Evaluate
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		memory = ports.Memory
		return evaluate(ctx, plan, ports)
	}
	// measure runs a program and reports what it allocated in all and the
	// most it had reserved at once.
	measure := func(t *testing.T, example catalogNumberExample, program string) (allocated, reserved int64, outcome string) {
		t.Helper()
		example.seed(t, f.Dir)
		memory = nil
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := f.Call(t, t.Context(), program+" >/dev/null")
		runtime.ReadMemStats(&after)
		// A program can be refused before it starts, which is an answer too.
		if toolrejection.AsToolReject(err) == nil {
			testutil.FailErr(t, program, err)
		}
		if memory != nil {
			peak := memory.Peak()
			reserved = peak.Working + peak.State
		}
		return int64(after.TotalAlloc - before.TotalAlloc), reserved, out
	}
	check := func(t *testing.T, example catalogNumberExample, program, small string) {
		t.Helper()
		base, _, outcome := measure(t, example, strings.ReplaceAll(program, numberMark, small))
		if outcome == "" {
			t.Fatalf("%s with %s did not start", program, small)
		}
		if refused := decodeProgramOutcome(t, outcome).Refusal; refused != nil {
			t.Logf("%s with %s is refused: %s", program, small, refused.Code)
		}
		// A buffer that grows by doubling allocates a few times what it
		// holds; the rest is the entry's own work for one command.
		const growth, entry = 4, 8 << 20
		// The first number is far above that allowance and small enough to
		// be harmless where the rule is broken.
		for _, number := range []string{"16777216", "9223372036854775807", "1" + strings.Repeat("0", 30)} {
			run := strings.ReplaceAll(program, numberMark, number)
			allocated, reserved, _ := measure(t, example, run)
			if allocated-base > growth*reserved+entry {
				t.Fatalf("%s allocated %d bytes more than with %s and had reserved %d", run, allocated-base, small, reserved)
			}
		}
	}

	for _, program := range numberPrograms {
		t.Run(program, func(t *testing.T) { check(t, catalogNumberExample{}, program, "2") })
	}
	for _, spec := range catalog.Commands {
		if spec.Owner == "git" || spec.Family == "python" {
			continue // Another program reads these numbers, in its own memory.
		}
		var example catalogNumberExample
		testutil.FailErr(t, "decode the example of "+spec.Name, json.Unmarshal(spec.Example, &example))
		for _, form := range spec.Forms {
			if form.Arity == 0 {
				continue
			}
			for _, sample := range form.SampleValues {
				for _, value := range numberForms(form.ValueRole, sample) {
					option := form.Spellings[0]
					t.Run(spec.Name+" "+option+" "+value, func(t *testing.T) {
						at := strings.LastIndex(example.Program+" ", spec.Name+" ")
						if at < 0 {
							t.Fatalf("the example %q does not run %s", example.Program, spec.Name)
						}
						at += len(spec.Name)
						words := " " + option + " '" + value + "'"
						if strings.HasSuffix(option, "=") {
							words = " " + option + "'" + value + "'"
						}
						check(t, example, example.Program[:at]+words+example.Program[at:], "1")
					})
				}
			}
		}
	}
}
