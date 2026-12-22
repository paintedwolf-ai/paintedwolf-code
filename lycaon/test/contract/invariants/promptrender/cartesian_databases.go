package promptrender

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type databaseAxis struct {
	label, namespace, basename, operand string
	save, hidden                        bool
}

var databaseTopologies = [][]databaseAxis{
	nil,
	{{"Draft", "db", "Draft.db", `"$db/Draft.db"`, true, false}},
	{{"Agent Folder", "db", "Agent Folder.db", `"$db/Agent Folder.db"`, true, false}},
	{{"restricted", "db", "restricted.db", `"$db/restricted.db"`, false, true}, {"src", "db", "src.db", `"$db/src.db"`, false, false}, {"lib", "db", "lib.db", `"$db/lib.db"`, true, false}},
	{{"src", "db", "src.db", `"$db/src.db"`, false, false}, {"lib", "db", "lib.db", `"$db/lib.db"`, true, false}},
	{{"lib", "db", "lib.db", `"$db/lib.db"`, true, false}, {"src", "db", "src.db", `"$db/src.db"`, false, false}},
	{{"lib", "db", "lib.db", `"$db/lib.db"`, true, false}, {"src", "db", "src.db", `"$db/src.db"`, true, false}},
	{{"records", "db", "records.db", `"$db/records.db"`, false, false}},
	{{"reassigned", "db", "reassigned~291294a6.db", `"$db/reassigned~291294a6.db"`, true, false}},
	{{strings.Repeat("long", 22), "db", strings.Repeat("long", 22) + ".db", `"$db/` + strings.Repeat("long", 22) + `.db"`, true, false}},
	{{"$x%", "db_2", "$x%25.db", `"$db_2/\$x%25.db"`, false, false}},
	{{"名", "db_27", "%E5%90%8D.db", `"$db_27/%E5%90%8D.db"`, true, false}},
}

// Check each frozen request against its independent program-mode table,
// including cache hits. Labels alone never stand for executable operands.
func databaseCellError(rows []map[string]any, roots []databaseAxis, read, save bool, arm prompts.DatabaseDiscovery) error {
	if len(rows) != len(roots) {
		return fmt.Errorf("root count changed")
	}
	first := true
	for i, row := range rows {
		root := roots[i]
		claim, shown := row["database"].(prompts.DatabaseClaim)
		want := read && !root.hidden
		if shown != want {
			return fmt.Errorf("root %d visible=%t want %t", i, shown, want)
		}
		if shown && (claim.Operand != root.operand || claim.Writable != (save && root.save)) {
			return fmt.Errorf("root %d has wrong binding or mode", i)
		}
		eligible := shown && first
		wantCompact := prompts.CompactHints{}
		if eligible {
			switch arm {
			case prompts.DatabaseIndex, prompts.DatabaseAbsent, prompts.DatabaseUndisclosed, prompts.DatabaseNames, prompts.DatabasePurpose, prompts.DatabaseWorked:
				// These arms do not use compact teaching.
			case prompts.DatabaseCompact:
				wantCompact = prompts.CompactHints{Callers: true, Schema: true, Coverage: true}
			case prompts.DatabaseNoPurpose:
				wantCompact = prompts.CompactHints{Schema: true, Coverage: true}
			case prompts.DatabaseNoDiscovery:
				wantCompact = prompts.CompactHints{Callers: true, Coverage: true}
			case prompts.DatabaseNoCoverage:
				wantCompact = prompts.CompactHints{Callers: true, Schema: true}
			case prompts.DatabaseWithScope:
				wantCompact = prompts.CompactHints{Callers: true, Schema: true, Coverage: true, Ranking: true, Scope: true}
			case prompts.DatabaseWithExample:
				wantCompact = prompts.CompactHints{Callers: true, Schema: true, Coverage: true, Ranking: true}
			case prompts.DatabaseDirect:
				wantCompact = prompts.CompactHints{Callers: true, Coverage: true, Ranking: true}
			}
		}
		worked := eligible && arm == prompts.DatabaseWorked
		if (claim.Namespace != "") != worked || claim.Compact != wantCompact || claim.Example != ((worked || wantCompact.Ranking) && len(root.operand) <= 44) {
			return fmt.Errorf("root %d has wrong database binding for %s", i, arm)
		}
		first = first && !shown
	}
	return nil
}

// Dedup only identical inputs to the final projection within one sweep.
// Distinct role, policy and template revision combinations still run independently.
type databaseProjection struct {
	revision, profile                          string
	mode                                       api.SessionMode
	command, query, save, list, python, folder bool
}

var databaseArms = prompts.DatabaseTrials()

type pythonRoute struct{ runtime, collision, writable bool }

var pythonRoutes = []pythonRoute{
	{false, false, false},
	{false, true, false},
	{true, false, false},
	{true, false, true},
	{true, true, false},
}

func databaseCellCount() int { return len(databaseTopologies) * len(databaseArms) * len(pythonRoutes) }
func checkDatabaseCartesian(ctx context.Context, engine *prompts.FileTemplateEngine, label, revision string, mode api.SessionMode, auth hoststate.TurnAuthority, cache *hoststate.RenderCache, sum *CartesianSummary) error {
	read := auth.Reach.Status("command") == toolreach.Callable && auth.Reach.AcceptsField("command", "command") && auth.Reach.ProgramMode("sqlite3", "query")
	save := read && mode != api.SessionModeAsk && auth.Reach.ProgramMode("sqlite3", "session")
	pk := databaseProjection{revision, auth.Reader.ProfileID(), mode, auth.Reader.Held()["command"], read, save, auth.Reader.CanReachProgram("ls"), auth.Reach.Status("python") == toolreach.Callable, auth.PythonRuntime && auth.Reach.Status("python") == toolreach.Callable && auth.Reach.AcceptsField("python", "code")}
	if sum.databaseProjections == nil {
		sum.databaseProjections = map[databaseProjection]bool{}
	}
	if sum.databaseProjections[pk] {
		sum.DatabaseCells += databaseCellCount()
		sum.addPython(sum.databasePython[pk])
		return nil
	}
	sum.databaseProjections[pk] = true
	lessons := databasePython{programs: map[PythonProgram]int{}, sqlWrites: map[SQLWriteProgram]int{}}
	defer func() {
		if sum.databasePython == nil {
			sum.databasePython = map[databaseProjection]databasePython{}
		}
		sum.databasePython[pk] = lessons
		sum.addPython(lessons)
	}()
	// Project only the varying addressing inputs used in the folder sweep.
	// Each real command recipient must observe both sides of the sibling gate.
	var addressing [3]string
	for n := 1; n <= 2; n++ {
		// Topology rows use the variables src_0, src_1, … with the first active.
		rows := make([]map[string]any, n)
		for i := range rows {
			rows[i] = map[string]any{"variable": fmt.Sprintf("src_%d", i), "is_active": i == 0}
		}
		vars := map[string]any{"root_count": n, "profile_has_command": pk.command}
		prompts.SetWorkspaceRootRows(vars, rows, 0)
		text, err := engine.Render(ctx, "partials/multi-root-addressing.md", vars)
		if err != nil {
			return err
		}
		addressing[n] = strings.TrimSpace(text)
	}
	if (addressing[1] != addressing[2]) != pk.command {
		return fmt.Errorf("%s: sibling guidance does not track recipient command reach", label)
	}
	unresolved, err := engine.Render(ctx, "partials/workspace-unresolved.md", nil)
	if err != nil {
		return fmt.Errorf("render unresolved calls pointer: %w", err)
	}
	if strings.TrimSpace(unresolved) == "" {
		return errors.New("unresolved calls pointer rendered empty")
	}
	unresolved = strings.TrimSpace(unresolved)
	for axis, roots := range databaseTopologies {
		refs := make([]projectroot.RootRef, len(roots))
		for i, r := range roots {
			refs[i] = projectroot.RootRef{ID: fmt.Sprintf("%d-%d", axis, i), Label: r.label, Variable: fmt.Sprintf("src_%d", i), Path: "/work/src", IsPrimary: i == 0}
		}
		for _, arm := range databaseArms {
			for _, route := range pythonRoutes {
				py := route.runtime && !route.collision
				disclose := read && arm != prompts.DatabaseAbsent && arm != prompts.DatabaseUndisclosed
				worked := arm == prompts.DatabaseWorked
				rows, omitted := prompts.WorkspaceRootRows(refs, "")
				for i, row := range rows {
					root := roots[i]
					row["requires_exact_approval"] = root.hidden
					row["python_folder_candidate"] = prompts.BindFolder(refs[i], auth.Reader.ProfileID())
					row["database_root_generation"] = int64(axis)
					row["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(refs[i], auth.Reader.ProfileID()), Discovery: arm, Python: py, PythonWritable: py && route.writable && root.save, Basename: root.basename, RootGeneration: int64(axis), Namespace: root.namespace, Operand: root.operand, Writable: root.save}
				}
				if auth.Reader.ProfileID() == prompts.CoordinatorProfileID && (arm == prompts.DatabaseNames || arm == prompts.DatabaseIndex) && len(rows) > 0 {
					if err := databaseChangeNotice(ctx, engine, auth, refs, rows, roots, disclose, arm == prompts.DatabaseIndex); err != nil {
						return fmt.Errorf("database kick %s topology %d: %w", label, axis, err)
					}
				}
				projected := prompts.DatabaseClaims(auth.Reader, rows)
				if err := databaseCellError(projected, roots, disclose, save, arm); err != nil {
					return fmt.Errorf("database projection %s topology %d: %w", label, axis, err)
				}
				vars := map[string]any{"root_count": len(rows), "profile_has_command": auth.Reader.Held()["command"]}
				prompts.SetWorkspaceRootRows(vars, projected, omitted)
				key := renderCacheKeyForVars("database-workspace", revision, nil, vars)
				rendered, reused, err := cache.RenderOrReuse(key, func() (string, error) { return engine.Render(ctx, "partials/workspace-roots.md", vars) })
				if err != nil {
					return err
				}

				if n := min(2, len(rows)); n > 0 {
					before, after, found := strings.Cut(rendered, addressing[n])
					if !found || !strings.HasSuffix(before, "\n") || !strings.HasPrefix(after, "\n") {
						return fmt.Errorf("%s: lost addressing block boundary in %s topology %d", label, arm, axis)
					}
				}
				first := true
				visibleDatabases := 0
				folderKey := ""
				inline, fallback, query, firstWritable, firstPythonSave, anyWritable := false, false, false, false, false, false
				var firstSQLWrite SQLWriteProgram
				for i, row := range projected {
					claim, shown := row["database"].(prompts.DatabaseClaim)
					code := claim.PythonOperand
					if pk.folder && folderKey == "" && !roots[i].hidden {
						folderKey = refs[i].Variable
					}
					if claim.Index != (arm == prompts.DatabaseIndex && shown && first) {
						return fmt.Errorf("%s: wrong index selection", label)
					}
					if claim.Index && !auth.Reach.ProgramInvocation(ctx, "sqlite3", "@"+roots[i].namespace+"/"+roots[i].basename, ".tables") {
						return fmt.Errorf("%s: discovery denied", label)
					}
					if strings.Contains(rendered, roots[i].operand) != shown {
						return fmt.Errorf("database operand mismatch %s axis %d root %d arm %s", label, axis, i, arm)
					}
					if disclose && !roots[i].hidden {
						visibleDatabases++
					}
					if shown && claim.Writable {
						anyWritable = true
					}
					if shown && first {
						firstWritable = claim.Writable
						firstPythonSave = claim.PythonSave
						if worked && claim.Writable && claim.Example {
							firstSQLWrite = SQLWriteProgram{Namespace: roots[i].namespace, Basename: roots[i].basename}
						}
					}
					want := shown && first && worked && py && pk.python
					wantPySave := want && claim.Writable && route.writable
					if shown && first && claim.PythonSave != wantPySave {
						return fmt.Errorf("database PythonSave %s axis %d root %d = %t, want %t", label, axis, i, claim.PythonSave, wantPySave)
					}
					example := want && len(roots[i].operand) <= 24
					inline = inline || example
					fallback = fallback || want && !example
					if want {
						lessons.cells++
						help, err := prompts.NewGuidanceRenderer(engine).RenderWithReach(ctx, auth.Reach, "enrich/workspace-python", prompts.WorkspacePythonFacts(roots[i].namespace, roots[i].basename, claim.PythonSave))
						if err != nil {
							return err
						}
						connection, err := engine.Render(ctx, "partials/workspace-python.md", prompts.WorkspacePythonFacts(roots[i].namespace, roots[i].basename, claim.PythonSave))
						if err != nil {
							return err
						}
						staging, err := engine.Render(ctx, "partials/workspace-python-staging.md", map[string]any{"python_staging_writable": claim.PythonSave})
						if err != nil {
							return err
						}
						if strings.TrimSpace(connection) == "" || !strings.Contains(help, connection) || strings.Contains(rendered, connection) != example {
							return fmt.Errorf("database Python help disagrees with database projection %s axis %d root %d", label, axis, i)
						}
						if strings.TrimSpace(staging) == "" || !strings.Contains(help, strings.TrimSpace(staging)) || !strings.Contains(rendered, strings.TrimSpace(staging)) {
							return fmt.Errorf("database Python staging partial mismatch %s axis %d root %d", label, axis, i)
						}
						if !claim.PythonSave {
							if err := checkNoWriteFormsInReadOnlyCell(help); err != nil {
								return fmt.Errorf("database Python help %s axis %d root %d: %w", label, axis, i, err)
							}
						}
						// The cell's taught program(s) are the inline block(s) when shown,
						// otherwise the program(s) its help delivers.
						surface, source := PythonStanding, rendered
						if !example {
							surface, source = PythonHelp, help
						}
						programs := pythonPrograms(source)
						wantPrograms := 1
						if claim.PythonSave {
							wantPrograms = 2
						}
						if len(programs) != wantPrograms {
							return fmt.Errorf("database Python %s axis %d root %d taught %d programs, want %d", label, axis, i, len(programs), wantPrograms)
						}
						for idx, prog := range programs {
							lessons.programs[PythonProgram{Surface: surface, Code: prog, Namespace: roots[i].namespace, Basename: roots[i].basename, Writable: idx > 0}]++
						}
					}
					expected := prompts.PythonDatabase{}
					if example {
						expected = prompts.PythonDatabase{Namespace: `"` + roots[i].namespace + `"`, Basename: `"` + roots[i].basename + `"`}
					}
					if code != expected || claim.PythonHelp != (want && !example) {
						return fmt.Errorf("database Python route %s axis %d root %d wrong for %s %+v", label, axis, i, arm, route)
					}
					query = query || claim.Example
					if claim.Purpose != (shown && first && arm == prompts.DatabasePurpose) {
						return fmt.Errorf("database purpose mismatched %s", label)
					}
					first = first && !shown
				}
				if !anyWritable {
					if err := checkNoWriteFormsInReadOnlyCell(rendered); err != nil {
						return fmt.Errorf("database read-only cell %s axis %d arm %s: %w", label, axis, arm, err)
					}
				}
				if err := checkPythonFolder(rendered, folderKey); err != nil {
					return fmt.Errorf("%s: %w", label, err)
				}
				taught := !first && worked
				ranked := !first && (worked || arm == prompts.DatabaseDirect || arm == prompts.DatabaseWithExample || arm == prompts.DatabaseWithScope)
				wantSQLWrite := taught && firstWritable && query
				sqlWrite, err := checkDatabasePrograms(rendered, roots, disclose, taught && pk.list && visibleDatabases > 1, query, !first && arm == prompts.DatabaseIndex, wantSQLWrite)
				if err != nil {
					return fmt.Errorf("database commands %s axis %d arm %s: %w", label, axis, arm, err)
				}
				if wantSQLWrite && sqlWrite != "" {
					firstSQLWrite.SQL = sqlWrite
					lessons.sqlWrites[firstSQLWrite]++
				}
				// Every lesson naming calls points once to unresolved_calls.
				calls := !first && !slices.Contains([]prompts.DatabaseDiscovery{prompts.DatabaseIndex, prompts.DatabaseNames, prompts.DatabaseNoCoverage}, arm)
				if n := strings.Count(rendered, unresolved); n > 1 || (n == 1) != calls {
					return fmt.Errorf("database %s axis %d arm %s points to unresolved calls %d times", label, axis, arm, n)
				}
				wantInline := 0
				if inline {
					wantInline = 1
					if firstPythonSave {
						wantInline = 2
					}
				}
				if n := len(pythonPrograms(rendered)); n != wantInline {
					return fmt.Errorf("database Python %s axis %d arm %s rendered %d programs, want %d", label, axis, arm, n, wantInline)
				}
				if strings.Contains(rendered, "sqlite3.connect(") != inline || strings.Contains(rendered, `python(module="portablepython.help", args=["sqlite3"])`) != fallback || (query || strings.Contains(rendered, "`SELECT ")) != ranked {
					return fmt.Errorf("database disclosure mismatch %s axis %d arm %s %+v", label, axis, arm, route)
				}
				sum.DatabaseCells++
				if reused {
					sum.DatabaseReuses++
				}
			}
		}
	}
	return nil
}

// Exercise the same typed root event and recipient projection as a delivered
// attachment. Only the current inventory may publish database bindings.
func databaseChangeNotice(ctx context.Context, engine *prompts.FileTemplateEngine, auth hoststate.TurnAuthority, refs []projectroot.RootRef, rows []map[string]any, roots []databaseAxis, disclose, index bool) error {
	kick := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, refs[0].ID)
	after := kick["after"].([]map[string]any)
	folderKey := ""
	for i, row := range after {
		row["requires_exact_approval"] = roots[i].hidden
		row["database_candidate"] = rows[i]["database_candidate"]
		row["database_root_generation"] = rows[i]["database_root_generation"]
		row["python_folder_candidate"] = prompts.BindFolder(refs[i], auth.Reader.ProfileID())
		if folderKey == "" && !roots[i].hidden && auth.PythonRuntime && auth.Reach.Status("python") == toolreach.Callable && auth.Reach.AcceptsField("python", "code") {
			folderKey = refs[i].Variable
		}
	}
	rendered, err := engine.RenderKick(ctx, auth.Reader, "coordinator-roots-changed", kick)
	if err != nil {
		return err
	}
	if err := checkPythonFolder(rendered, folderKey); err != nil {
		return err
	}
	hasOperand := false
	for i, root := range roots {
		want := 0
		if disclose && !root.hidden {
			want = 1
			hasOperand = true
		}
		if strings.Count(rendered, root.operand) != want {
			return fmt.Errorf("root %d visibility disagrees with attachment", i)
		}
	}
	_, err = checkDatabasePrograms(rendered, roots, disclose, false, false, index && hasOperand, false)
	return err
}

// PythonProgram is one distinct taught program with the operand facts it
// must reach. Cells that teach identical programs share one execution.
type PythonProgram struct {
	Surface, Code, Namespace, Basename string
	Writable                           bool
}

// SQLWriteProgram is one distinct taught SQL write command from a writable
// database cell.
type SQLWriteProgram struct {
	Namespace, Basename, SQL string
}

const (
	PythonStanding = "standing"
	PythonHelp     = "help"
)

func pythonPrograms(text string) []string {
	var out []string
	for _, part := range strings.Split(text, "```python\n")[1:] {
		if code, _, ok := strings.Cut(part, "```"); ok && strings.Contains(code, "sqlite3.connect(") {
			out = append(out, code)
		}
	}
	return out
}

type databasePython struct {
	cells     int
	programs  map[PythonProgram]int
	sqlWrites map[SQLWriteProgram]int
}

func (sum *CartesianSummary) addPython(p databasePython) {
	sum.PythonCells += p.cells
	for program, n := range p.programs {
		if sum.PythonPrograms == nil {
			sum.PythonPrograms = map[PythonProgram]int{}
		}
		sum.PythonPrograms[program] += n
	}
	for writeCmd, n := range p.sqlWrites {
		if sum.SQLWritePrograms == nil {
			sum.SQLWritePrograms = map[SQLWriteProgram]int{}
		}
		sum.SQLWritePrograms[writeCmd] += n
	}
}
