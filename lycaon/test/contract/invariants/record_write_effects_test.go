package invariants_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestRecordWriteServiceEffectClassConfinement(t *testing.T) {
	t.Parallel()
	const mod = "github.com/lycaon/lycaon"
	svcPath := mod + "/internal/fx.Apply"

	cases := map[string]struct {
		body   string
		effect recordrelations.EffectClass
		want   invariantstest.Outcome
	}{
		"host_state_clean": {
			body:   "package fx\n\nfunc Apply() error { return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_permits_pure_http_helper": {
			body:   "package fx\n\nimport \"net/http\"\n\nfunc Apply() error { _ = http.StatusText(200); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_direct_helper": {
			body:   "package fx\n\nimport \"os\"\n\nfunc Apply() error { return helper() }\nfunc helper() error { return os.WriteFile(\"x\", nil, 0o600) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_workspace_via_callback": {
			body:   "package fx\n\nimport \"os\"\n\nfunc run(fn func() error) error { return fn() }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc Apply() error { return run(writer) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_workspace_via_struct_field_callback": {
			body:   "package fx\n\nimport \"os\"\n\ntype svc struct { hook func() error }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc newSvc() svc { return svc{hook: writer} }\nfunc Apply() error { s := newSvc(); return s.hook() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_unproved_callback_dispatch": {
			body:   "package fx\n\nfunc Apply(cb func() error) error { return cb() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_unproved_function_field_dispatch": {
			body:   "package fx\n\ntype svc struct { hook func() error }\nfunc Apply(s svc) error { return s.hook() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_process_launch": {
			body:   "package fx\n\nimport \"os/exec\"\n\nfunc Apply() error { _ = exec.Command(\"true\"); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_process_cmd_run": {
			body:   "package fx\n\nimport \"os/exec\"\n\nfunc Apply(c *exec.Cmd) error { return c.Run() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_unproved_external_package": {
			body:   "package fx\n\nimport \"os/signal\"\n\nfunc Apply() error { signal.Reset(); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_egress_via_interface_dispatch": {
			body:   "package fx\n\nimport \"net/http\"\n\ntype poster interface { Post() error }\ntype livePoster struct{}\nfunc (livePoster) Post() error { _, err := http.Get(\"https://example.com\"); return err }\nfunc dispatch(p poster) error { return p.Post() }\nfunc Apply() error { return dispatch(livePoster{}) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_unproved_interface_dispatch": {
			body:   "package fx\n\ntype opaque interface { Act() error }\nfunc Apply(o opaque) error { return o.Act() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_permits_a_method_only_a_pure_package_implements": {
			body:   "package fx\n\nimport \"reflect\"\n\nfunc Apply() error { _ = reflect.TypeFor[int]().Kind(); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_rejects_an_open_interface_of_a_pure_package": {
			body:   "package fx\n\nimport \"io\"\n\nfunc Apply(w io.Writer) error { _, err := w.Write(nil); return err }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_permits_reading_a_file": {
			body:   "package fx\n\nimport \"os\"\n\nfunc Apply() error { _, err := os.Stat(\"x\"); return err }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_follows_a_callback_captured_by_a_literal": {
			body:   "package fx\n\nfunc tx(fn func() error) error { return fn() }\nfunc run(fn func() error) error { return tx(func() error { return fn() }) }\nfunc Apply() error { return run(func() error { return nil }) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_captured_callback_of_a_later_call": {
			body:   "package fx\n\nimport \"os\"\n\nfunc tx(fn func() error) error { return fn() }\nfunc run(fn func() error) error { return tx(func() error { return fn() }) }\nfunc clean() error { return nil }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc Apply() error { if err := run(clean); err != nil { return err }; return run(writer) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_follows_a_recursion_that_passes_its_callback_on": {
			body:   "package fx\n\nfunc walk(depth int, visit func() error) error { if depth == 0 { return visit() }; return walk(depth-1, visit) }\nfunc Apply() error { return walk(3, func() error { return nil }) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_behind_a_recursion_that_wraps_its_callback": {
			body:   "package fx\n\nimport \"os\"\n\nfunc walk(depth int, visit func() error) error { if depth == 0 { return visit() }; return walk(depth-1, func() error { return visit() }) }\nfunc clean() error { return nil }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc Apply() error { if err := walk(3, clean); err != nil { return err }; return walk(3, writer) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_workspace_behind_callbacks_wrapped_in_every_combination": {
			body:   wrappedInEveryCombination(40),
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_follows_a_copied_function_field": {
			body:   "package fx\n\ntype svc struct { now func() int }\nfunc open() svc { now := func() int { return 1 }; return svc{now: now} }\nfunc (s svc) bound() svc { return svc{now: s.now} }\nfunc Apply() error { _ = open().bound().now(); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_copied_function_field": {
			body:   "package fx\n\nimport \"os\"\n\ntype source struct { write func() error }\ntype svc struct { write func() error }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc open() source { return source{write: writer} }\nfunc Apply() error { s := svc{write: open().write}; return s.write() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_follows_a_variable_captured_by_a_field_literal": {
			body:   "package fx\n\ntype hooks struct { insert func() error }\nfunc open() hooks { record := func() error { return nil }; return hooks{insert: func() error { return record() }} }\nfunc Apply() error { return open().insert() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_variable_captured_by_a_field_literal": {
			body:   "package fx\n\nimport \"os\"\n\ntype hooks struct { insert func() error }\nfunc open(write bool) hooks { record := func() error { return nil }; if write { record = func() error { return os.WriteFile(\"x\", nil, 0o600) } }; return hooks{insert: func() error { return record() }} }\nfunc Apply() error { return open(true).insert() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_a_parameter_captured_by_a_field_literal": {
			body:   "package fx\n\ntype hooks struct { insert func() error }\nfunc open(record func() error) hooks { if record == nil { record = func() error { return nil } }; return hooks{insert: func() error { return record() }} }\nfunc Apply() error { return open(nil).insert() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_follows_a_returned_function": {
			body:   "package fx\n\nfunc open(id string) (func() string, error) { return func() string { return id }, nil }\nfunc run(fn func() string) { _ = fn() }\nfunc given() func() string { return func() string { return \"\" } }\nfunc Apply() error { fn, err := open(\"x\"); _ = fn(); run(given()); return err }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_a_returned_function": {
			body:   "package fx\n\nimport \"os\"\n\nfunc open(path string) func() error { return func() error { return os.WriteFile(path, nil, 0o600) } }\nfunc run(fn func() error) error { return fn() }\nfunc Apply() error { return run(open(\"x\")) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_follows_a_package_variable": {
			body:   "package fx\n\nimport \"sync\"\n\nvar names = sync.OnceValue(func() int { return 1 })\n\nfunc Apply() error { _ = names(); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_reaches_workspace_via_a_package_variable_set_elsewhere": {
			body:   "package fx\n\nimport \"os\"\n\nvar save = func() error { return nil }\n\nfunc Register() { save = func() error { return os.WriteFile(\"x\", nil, 0o600) } }\nfunc Apply() error { return save() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_reaches_workspace_via_a_method_of_a_generic_type": {
			body:   "package fx\n\nimport \"os\"\n\ntype box[T any] struct{ v T }\n\nfunc (box[T]) save() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc Apply() error { return box[int]{}.save() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_rejects_a_returned_function_from_elsewhere": {
			body:   "package fx\n\nvar hooks []func() error\n\nfunc pick() (int, func() error) { return 0, hooks[0] }\nfunc Apply() error { _, fn := pick(); return fn() }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_permits_an_own_interface_that_only_pure_types_fit": {
			body:   "package fx\n\nimport \"database/sql\"\n\ntype row interface { Scan(dest ...any) error }\nfunc read(r row) error { return r.Scan() }\nfunc Apply(r *sql.Row) error { return read(r) }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"host_state_rejects_an_own_interface_that_an_unproved_type_fits": {
			body:   "package fx\n\nimport (\n\t\"bytes\"\n\t\"os\"\n)\n\ntype sink interface { WriteString(s string) (int, error) }\nvar _ *bytes.Buffer\nvar _ *os.File\nfunc Apply(s sink) error { _, err := s.WriteString(\"x\"); return err }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
		"host_state_permits_absent_callback_and_context_cancel": {
			body:   "package fx\n\nimport \"context\"\n\nfunc run(done func()) { if done != nil { done() } }\nfunc Apply() error { _, cancel := context.WithCancel(context.Background()); defer cancel(); run(nil); return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Passes,
		},
		"workspace_allows_write": {
			body:   "package fx\n\nimport \"os\"\n\nfunc Apply() error { return os.WriteFile(\"x\", nil, 0o600) }\n",
			effect: recordrelations.EffectWorkspace,
			want:   invariantstest.Passes,
		},
		"workspace_reaches_egress_client_do": {
			body:   "package fx\n\nimport \"net/http\"\n\nfunc Apply() error { var c http.Client; req, _ := http.NewRequest(\"GET\", \"https://example.com\", nil); _, err := c.Do(req); return err }\n",
			effect: recordrelations.EffectWorkspace,
			want:   invariantstest.Violates,
		},
		"missing_service_symbol": {
			body:   "package fx\n\nfunc Other() error { return nil }\n",
			effect: recordrelations.EffectHostState,
			want:   invariantstest.Violates,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			files := map[string]string{
				"lycaon/internal/fx/fx.go": tc.body,
			}
			rule := invariants.Invariant{
				Name:    "fixture-record-write-effect",
				Claim:   "The service stays within the declared effect class.",
				Anchors: []invariants.Anchor{invariants.Package("internal/fx")},
				Check: func(r *invariants.Run) {
					forbiddencalls.CheckServiceEffectClass(r, r.Types(), "fixture_rel", svcPath, tc.effect)
				},
			}
			wantCount := 0
			if tc.want == invariantstest.Violates {
				wantCount = 1
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), tc.want, wantCount)
		})
	}
}

// wrappedInEveryCombination passes two callbacks down through functions that each
// wrap one or the other, so the pairs that arrive double with every level.
func wrappedInEveryCombination(levels int) string {
	var body strings.Builder
	body.WriteString("package fx\n\nimport \"os\"\n\nfunc clean() error { return nil }\nfunc writer() error { return os.WriteFile(\"x\", nil, 0o600) }\nfunc Apply() error { return level0(clean, writer) }\n")
	for i := range levels {
		fmt.Fprintf(&body, "func level%d(a, b func() error) error { if a == nil { return level%d(func() error { return a() }, b) }; return level%d(a, func() error { return b() }) }\n", i, i+1, i+1)
	}
	fmt.Fprintf(&body, "func level%d(a, b func() error) error { if err := a(); err != nil { return err }; return b() }\n", levels)
	return body.String()
}

// An implementation counts for a service unless only tests can link it.
func TestRecordWriteServiceIgnoresTestImplementations(t *testing.T) {
	t.Parallel()
	const (
		service = "github.com/lycaon/lycaon/internal/fx.Apply"
		fx      = "package fx\n\ntype Store interface { Save() error }\ntype rows struct{}\n\nfunc (rows) Save() error { return nil }\nfunc Apply(s Store) error { return s.Save() }\n"
		writer  = "type Files struct{}\n\nfunc (Files) Save() error { return os.WriteFile(\"x\", nil, 0o600) }\n"
	)
	for name, tc := range map[string]struct {
		imports string
		want    invariantstest.Outcome
		count   int
	}{
		"host implementation": {"import \"os\"\n", invariantstest.Violates, 1},
		"test implementation": {"import (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc New(testing.TB) Files { return Files{} }\n", invariantstest.Passes, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rule := invariants.Invariant{
				Name:    "fixture-record-write-effect",
				Claim:   "The service stays within the declared effect class.",
				Anchors: []invariants.Anchor{invariants.Package("internal/fx")},
				Check: func(r *invariants.Run) {
					forbiddencalls.CheckServiceEffectClass(r, r.Types(), "fixture_rel", service, recordrelations.EffectHostState)
				},
			}
			invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/fx/fx.go":       fx,
				"lycaon/internal/files/files.go": "package files\n\n" + tc.imports + "\n" + writer,
			}), rule), tc.want, tc.count)
		})
	}
}

// A service of the shipped catalog that writes a file is reported where it writes.
func TestRecordWriteServicesStayWithinTheirDeclaredEffect(t *testing.T) {
	t.Parallel()
	const rows = "lycaon/internal/worker/worker_rows.go"
	res := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
		"lycaon/internal/recordrelations/catalog.go": "package recordrelations\n\nfunc All() {}\n",
		rows: "package worker\n\nimport \"os\"\n\ntype WorkerRows struct{}\n\nfunc (*WorkerRows) Apply() error { return os.WriteFile(\"x\", nil, 0o600) }\n",
	}), invariantstest.Rule(t, forbiddencalls.Family, "record-write-services-stay-within-effect-class"))
	const service = "github.com/lycaon/lycaon/internal/worker.(*WorkerRows).Apply"
	invariantstest.Expect(t, res, invariantstest.Violates, 0)
	invariantstest.ExpectSite(t, res.Violations, rows, 7, 43, invariants.ID{Call: "check", Finding: "violation", Key: "workers.workers.insert:" + service + ":" + service})
}
