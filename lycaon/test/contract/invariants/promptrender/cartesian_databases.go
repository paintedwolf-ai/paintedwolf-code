package promptrender

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	{{"lib", "db", "lib.db", `"$db/lib.db"`, true, false}, {"src", "db", "src.db", `"$db/src.db"`, false, false}},
	{{"lib", "db", "lib.db", `"$db/lib.db"`, true, false}, {"src", "db", "src.db", `"$db/src.db"`, true, false}},
	{{"reassigned", "db", "reassigned~291294a6.db", `"$db/reassigned~291294a6.db"`, true, false}},
	{{strings.Repeat("long", 22), "db", strings.Repeat("long", 22) + ".db", `"$db/` + strings.Repeat("long", 22) + `.db"`, true, false}},
	{{"-draft", "db", "-draft.db", `"$db/-draft.db"`, true, false}, {"--", "db", "--.db", `"$db/--.db"`, true, false}},
	{{"$x%", "db_2", "$x%25.db", `"$db_2/\$x%25.db"`, false, false}},
	{{"名", "db_27", "%E5%90%8D.db", `"$db_27/%E5%90%8D.db"`, true, false}},
}

// Check each frozen request against its independent program-mode table,
// including cache hits. Labels alone never stand for executable operands.
func databaseCellError(rows []map[string]any, roots []databaseAxis, read, save bool) error {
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
		if claim.Index != (shown && first) {
			return fmt.Errorf("root %d has wrong discovery selection", i)
		}
		first = first && !shown
	}
	return nil
}

// Dedup only identical inputs to the final projection within one sweep.
// Distinct role, policy and template revision combinations still run independently.
type databaseProjection struct {
	revision, profile            string
	mode                         api.SessionMode
	command, query, save, folder bool
	code, search                 bool
}

func databaseCellCount() int { return len(databaseTopologies) }
func checkDatabaseCartesian(ctx context.Context, engine *prompts.FileTemplateEngine, label, revision string, mode api.SessionMode, auth hoststate.TurnAuthority, cache *hoststate.RenderCache, sum *CartesianSummary) error {
	read := auth.Reach.Status("command") == toolreach.Callable && auth.Reach.AcceptsField("command", "command") && auth.Reach.ProgramMode("sqlite3", "query")
	save := read && mode != api.SessionModeAsk && auth.Reach.ProgramMode("sqlite3", "session")
	pk := databaseProjection{revision, auth.Reader.ProfileID(), mode, toolcontract.HoldsTool("command", auth.Reader.Held()), read, save, auth.PythonRuntime && auth.Reach.Status("python") == toolreach.Callable && auth.Reach.AcceptsField("python", "code"), auth.Reader.QueriesCode(), auth.Reader.CanReachProgram("rg")}
	if sum.databaseProjections == nil {
		sum.databaseProjections = map[databaseProjection]bool{}
	}
	if sum.databaseProjections[pk] {
		sum.DatabaseCells += databaseCellCount()
		sum.addPython(sum.databasePython[pk])
		return nil
	}
	sum.databaseProjections[pk] = true
	lessons := databasePython{programs: map[PythonProgram]int{}}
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
		vars := map[string]any{"root_count": n, "command_runs_programs": pk.command}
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
	for axis, roots := range databaseTopologies {
		refs := make([]projectroot.RootRef, len(roots))
		for i, r := range roots {
			refs[i] = projectroot.RootRef{ID: fmt.Sprintf("%d-%d", axis, i), Label: r.label, Variable: fmt.Sprintf("src_%d", i), Path: "/work/src", IsPrimary: i == 0}
		}
		rows, omitted := prompts.WorkspaceRootRows(refs, "")
		for i, row := range rows {
			root := roots[i]
			row["requires_exact_approval"] = root.hidden
			row["python_folder_candidate"] = prompts.BindFolder(refs[i], auth.Reader.ProfileID())
			row["database_root_generation"] = int64(axis)
			row["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: prompts.BindFolder(refs[i], auth.Reader.ProfileID()), RootGeneration: int64(axis), Operand: root.operand, Writable: root.save}
		}
		if auth.Reader.ProfileID() == prompts.CoordinatorProfileID && len(rows) > 0 {
			if err := databaseChangeNotice(ctx, engine, auth, refs, rows, roots, read); err != nil {
				return fmt.Errorf("database kick %s topology %d: %w", label, axis, err)
			}
		}
		projected := prompts.DatabaseClaims(auth.Reader, rows)
		if err := databaseCellError(projected, roots, read, save); err != nil {
			return fmt.Errorf("database projection %s topology %d: %w", label, axis, err)
		}
		if err := checkUnreadDatabases(ctx, engine, auth, rows, roots, read); err != nil {
			return fmt.Errorf("unread databases %s topology %d: %w", label, axis, err)
		}
		vars := map[string]any{"root_count": len(rows), "command_runs_programs": toolcontract.HoldsTool("command", auth.Reader.Held())}
		prompts.SetWorkspaceRootRows(vars, projected, omitted)
		key := renderCacheKeyForVars("database-workspace", revision, nil, vars)
		rendered, reused, err := cache.RenderOrReuse(key, func() (string, error) { return engine.Render(ctx, "partials/workspace-roots.md", vars) })
		if err != nil {
			return err
		}
		if n := min(2, len(rows)); n > 0 {
			before, after, found := strings.Cut(rendered, addressing[n])
			if !found || !strings.HasSuffix(before, "\n") || !strings.HasPrefix(after, "\n") {
				return fmt.Errorf("%s: lost addressing block boundary in topology %d", label, axis)
			}
		}
		first := true
		folderKey := ""
		for i, row := range projected {
			claim, shown := row["database"].(prompts.DatabaseClaim)
			if pk.folder && folderKey == "" && !roots[i].hidden {
				folderKey = refs[i].Variable
			}
			if claim.Code != (claim.Index && pk.code) || claim.TextSearch != (claim.Code && pk.search) {
				return fmt.Errorf("%s: axis %d root %d claims code=%t search=%t", label, axis, i, claim.Code, claim.TextSearch)
			}
			if strings.Contains(rendered, roots[i].operand) != shown {
				return fmt.Errorf("database operand mismatch %s axis %d root %d", label, axis, i)
			}
			// Package help is the only taught Python program. It reaches the
			// first eligible database through the recipient's own reach.
			if shown && first && pk.folder {
				lessons.cells++
				writable := save && roots[i].save
				help, err := prompts.NewGuidanceRenderer(engine).RenderWithReach(ctx, auth.Reach, "enrich/workspace-python", prompts.WorkspacePythonFacts(roots[i].namespace, roots[i].basename, writable))
				if err != nil {
					return err
				}
				// A read is always taught first. Only a database this recipient
				// may save adds the one write program.
				programs, want := pythonPrograms(help), 1
				if writable {
					want = 2
				}
				if len(programs) != want {
					return fmt.Errorf("database Python %s axis %d root %d taught %d programs, want %d", label, axis, i, len(programs), want)
				}
				for n, code := range programs {
					lessons.programs[PythonProgram{Surface: PythonHelp, Code: code, Namespace: roots[i].namespace, Basename: roots[i].basename, Writable: n > 0}]++
				}
			}
			first = first && !shown
		}
		if err := checkPythonFolder(rendered, folderKey, false); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		vars["session_scratch_dir"] = "/state/scratch/s1"
		prompts.SetWorkspaceRootRows(vars, projected, omitted)
		withScratch, _, err := cache.RenderOrReuse(renderCacheKeyForVars("database-workspace", revision, nil, vars), func() (string, error) { return engine.Render(ctx, "partials/workspace-roots.md", vars) })
		if err != nil {
			return err
		}
		if err := checkPythonFolder(withScratch, folderKey, true); err != nil {
			return fmt.Errorf("%s with scratch: %w", label, err)
		}
		if err := checkDatabasePrograms(ctx, auth.Reach, rendered, roots, read, !first); err != nil {
			return fmt.Errorf("database commands %s axis %d: %w", label, axis, err)
		}
		if n := len(pythonPrograms(rendered)); n != 0 {
			return fmt.Errorf("database standing block %s axis %d teaches %d Python programs", label, axis, n)
		}
		sum.DatabaseCells++
		if reused {
			sum.DatabaseReuses++
		}
	}
	return nil
}

// checkUnreadDatabases renders folders whose databases the host failed to read.
// A reader that could have used one is told, once, and nobody else is.
func checkUnreadDatabases(ctx context.Context, engine *prompts.FileTemplateEngine, auth hoststate.TurnAuthority, rows []map[string]any, roots []databaseAxis, read bool) error {
	bare := make([]map[string]any, len(rows))
	told := false
	for i, row := range rows {
		bare[i] = maps.Clone(row)
		prompts.ClearDatabaseClaims(bare[i])
		told = told || read && !roots[i].hidden
	}
	render := func() (string, error) {
		return engine.Render(ctx, "partials/workspace-folders.md", map[string]any{"folders": prompts.DatabaseClaims(auth.Reader, bare)})
	}
	silent, err := render()
	if err != nil {
		return err
	}
	prompts.MarkDatabasesUnread(bare)
	unread, err := render()
	if err != nil {
		return err
	}
	want := strings.Count(silent, "\n")
	if told {
		want++
	}
	if (unread != silent) != told || strings.Count(unread, "\n") != want {
		return fmt.Errorf("told=%t: %q after %q", told, unread, silent)
	}
	return checkUncheckedFolder(ctx, engine, auth, rows, roots, read)
}

// checkUncheckedFolder renders each folder once as the one that could not be
// checked. Its row says so, and every other row reads as if it were not there.
func checkUncheckedFolder(ctx context.Context, engine *prompts.FileTemplateEngine, auth hoststate.TurnAuthority, rows []map[string]any, roots []databaseAxis, read bool) error {
	render := func(rows []map[string]any) (string, error) {
		return engine.Render(ctx, "partials/workspace-folders.md", map[string]any{"folders": prompts.DatabaseClaims(auth.Reader, rows)})
	}
	for i := range rows {
		closed := make([]map[string]any, len(rows))
		for j, row := range rows {
			closed[j] = maps.Clone(row)
		}
		delete(closed[i], "database_candidate")
		silent, err := render(closed)
		if err != nil {
			return err
		}
		prompts.MarkFolderUnchecked(closed[i])
		unchecked, err := render(closed)
		if err != nil {
			return err
		}
		told := read && !roots[i].hidden
		want := strings.Count(silent, "\n")
		if told {
			want++
		}
		if (unchecked != silent) != told || strings.Count(unchecked, "\n") != want {
			return fmt.Errorf("unchecked folder %d told=%t: %q after %q", i, told, unchecked, silent)
		}
	}
	return nil
}

// Exercise the same typed root event and recipient projection as a delivered
// attachment. Only the current inventory may publish database bindings.
func databaseChangeNotice(ctx context.Context, engine *prompts.FileTemplateEngine, auth hoststate.TurnAuthority, refs []projectroot.RootRef, rows []map[string]any, roots []databaseAxis, disclose bool) error {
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
	if err := checkPythonFolder(rendered, folderKey, false); err != nil {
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
	return checkDatabasePrograms(ctx, auth.Reach, rendered, roots, disclose, hasOperand)
}

// PythonProgram is one distinct taught program with the operand facts it
// must reach. Cells that teach identical programs share one execution.
type PythonProgram struct {
	Surface, Code, Namespace, Basename string
	Writable                           bool
}

const PythonHelp = "help"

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
	cells    int
	programs map[PythonProgram]int
}

func (sum *CartesianSummary) addPython(p databasePython) {
	sum.PythonCells += p.cells
	for program, n := range p.programs {
		if sum.PythonPrograms == nil {
			sum.PythonPrograms = map[PythonProgram]int{}
		}
		sum.PythonPrograms[program] += n
	}
}
