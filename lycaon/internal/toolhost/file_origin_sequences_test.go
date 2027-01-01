//go:build darwin || linux

package toolhost

import (
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
)

// After any sequence of operations each file has the origins of everything that
// went into it, and no other. Sequences run in turn with one operation in a
// command, with three, with all, and with operations that report a failure after
// their change is made. Operations that are refused change nothing.
func TestEveryFileHasTheOriginsOfItsContent(t *testing.T) {
	t.Parallel()
	const length = 12
	ways := []struct {
		name     string
		together int
		late     bool
	}{{"one", 1, false}, {"three", 3, false}, {"all", length, false}, {"late failures", 1, true}}
	sequences := 8
	if !testing.Short() {
		sequences = 64
	}
	for seed := range sequences {
		way := ways[seed%len(ways)]
		t.Run(fmt.Sprintf("%d %s", seed, way.name), func(t *testing.T) {
			t.Parallel()
			model := newOriginModel(rand.New(rand.NewPCG(uint64(seed), 0)))
			f, failLate := sequenceFixture(t, way.late)
			startOriginRepository(t, f)
			gittest.Run(t, f.Dir, "worktree", "add", "-q", filepath.Join(f.ScratchDir, "copy"))
			var done []string
			for len(done) < length {
				var steps []originStep
				for range way.together {
					steps = append(steps, model.next())
				}
				var commands []string
				for _, step := range steps {
					commands = append(commands, step.command)
				}
				done = append(done, commands...)
				fails := way.late && steps[0].canFailLate
				failLate(fails)
				runOriginCommand(t, f, strings.Join(commands, "; "), fails)
				want := model.origins()
				if there, planned := originFiles(t, f), slices.Sorted(maps.Keys(want)); !slices.Equal(there, planned) {
					t.Fatalf("the files are\n%v, want\n%v, after:\n%s", there, planned, strings.Join(done, "\n"))
				}
				assertFileOrigins(t, f, want)
				if t.Failed() {
					t.Fatalf("after:\n%s", strings.Join(done, "\n"))
				}
			}
		})
	}
}

// sequenceFixture is originFixture. One that records changes can also be told to
// fail after each change it makes.
func sequenceFixture(t *testing.T, records bool) (*programtest.Fixture, func(bool)) {
	t.Helper()
	if !records {
		return originFixture(t), func(bool) {}
	}
	gittestsetup.Enable()
	f, journal, _, _ := composedMutationEntry(t)
	fillOriginFixture(t, f)
	late := false
	configure := f.Configure
	f.Configure = func(tc *tools.ToolContext) {
		scratch := tc.Host.SessionScratchDir
		configure(tc)
		tc.Host.SessionScratchDir = scratch
		if late {
			tc.Source.SourceMutations = unsettledEffects{journal}
		}
	}
	return f, func(fail bool) { late = fail }
}

func runOriginCommand(t *testing.T, f *programtest.Fixture, source string, fails bool) {
	t.Helper()
	raw, err := f.Call(t, t.Context(), source)
	if fails && err != nil {
		return
	}
	testutil.FailErr(t, "run "+source, err)
	if out := settledProgramOutcome(t, f, raw); (out.Status != 0) != fails {
		t.Fatalf("%s: status %d, stderr %q", source, out.Status, out.Stderr)
	}
}

// originFiles lists the files by the path that origins are recorded under. What
// Git, the app and Apple's developer tools keep beside them is left out.
func originFiles(t *testing.T, f *programtest.Fixture) []string {
	t.Helper()
	var files []string
	for prefix, root := range map[string]string{"": f.Dir, "@scratch": f.ScratchDir} {
		testutil.FailErr(t, "list the files", fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case entry.IsDir() && (path.Base(name) == ".git" || path.Base(name) == ".paintedwolf"):
				return fs.SkipDir
			case path.Base(name) != ".git" && path.Base(name) != "xcrun_db" && !entry.IsDir():
				files = append(files, path.Join(prefix, name))
			}
			return nil
		}))
	}
	slices.Sort(files)
	return files
}

// contentOrigins is a set of pageURL, otherURL and repoURL.
type contentOrigins uint8

const (
	fromPage contentOrigins = 1 << iota
	fromOther
	fromRepo
)

// originModel knows the origins of what each file and the object store hold. Paths are those of assertFileOrigins.
type originModel struct {
	rng     *rand.Rand
	files   map[string]contentOrigins
	folders map[string]bool
	store   contentOrigins
	indexed map[string]bool
	unpack  func() string // what the next change must be, if there is an archive
	named   int
}

// secondTree is a work tree of the project's repository.
const secondTree = "@scratch/copy"

func newOriginModel(rng *rand.Rand) *originModel {
	return &originModel{
		rng: rng,
		files: map[string]contentOrigins{
			"page.txt": fromPage, "other.txt": fromOther, "local.txt": 0, "sub/page.txt": 0, "repo/code.txt": fromRepo,
			secondTree + "/local.txt": 0, secondTree + "/sub/page.txt": 0,
		},
		folders: map[string]bool{".": true, "@scratch": true, "sub": true, "shelf": true, "repo": true, secondTree: true, secondTree + "/sub": true},
		indexed: map[string]bool{"local.txt": true, "sub/page.txt": true, secondTree + "/local.txt": true, secondTree + "/sub/page.txt": true},
	}
}

func (m *originModel) origins() map[string]string {
	named := map[string]string{}
	for file, from := range m.files {
		var urls []string
		for _, origin := range []struct {
			set contentOrigins
			url string
		}{{fromRepo, repoURL}, {fromOther, otherURL}, {fromPage, pageURL}} { // in the order of assertFileOrigins
			if from&origin.set != 0 {
				urls = append(urls, origin.url)
			}
		}
		named[file] = strings.Join(urls, " ")
	}
	return named
}

// originStep is a command. One that can fail late makes a single change, and in
// the project, where changes are recorded.
type originStep struct {
	command     string
	canFailLate bool
}

// next makes one change that is possible now, or one that is refused, and
// returns its command.
func (m *originModel) next() originStep {
	if unpack := m.unpack; unpack != nil {
		m.unpack = nil
		return originStep{command: unpack()}
	}
	for {
		var step originStep
		switch m.rng.IntN(14) {
		case 0, 1, 2:
			step = m.write()
		case 3, 4:
			step = m.copyOrMoveFile()
		case 5:
			step.command = m.remove()
		case 6, 7:
			step = m.copyOrMoveFolder()
		case 8:
			step.command = m.add()
		case 9:
			step.command = m.restore()
		case 10:
			step.command = m.refill()
		case 11, 12:
			step = m.pack()
		default:
			step.command = m.refuse()
		}
		if step.command != "" {
			return step
		}
	}
}

func inProject(places ...string) bool {
	return !slices.ContainsFunc(places, func(place string) bool { return strings.HasPrefix(place, "@scratch") })
}

func (m *originModel) write() originStep {
	target, there := m.target()
	command := "echo local"
	var sources []string
	switch m.rng.IntN(3) {
	case 0:
		sources = []string{m.pickFile()}
		command = "cat " + originWord(sources[0])
	case 1:
		sources = []string{m.pickFile(), m.pickFile()}
		command = "{ cat " + originWord(sources[0]) + "; cat " + originWord(sources[1]) + "; }"
	}
	if slices.Contains(sources, target) {
		return originStep{}
	}
	var from contentOrigins
	for _, source := range sources {
		from |= m.files[source]
	}
	redirect := " > "
	if m.rng.IntN(2) == 0 {
		redirect = " >> "
		if there {
			from |= m.files[target]
		}
	}
	m.files[target] = from
	return originStep{command + redirect + originWord(target), inProject(target)}
}

func (m *originModel) copyOrMoveFile() originStep {
	source := m.pickFile()
	target, _ := m.target()
	place := target
	if m.rng.IntN(3) == 0 {
		place = m.pick(m.folders)
		target = path.Join(place, path.Base(source))
	}
	if source == target || m.folders[target] {
		return originStep{}
	}
	m.files[target] = m.files[source]
	command := "cp "
	if m.rng.IntN(2) == 0 {
		command = "mv "
		delete(m.files, source)
	}
	return originStep{command + originWord(source) + " " + originWord(place), inProject(source, target)}
}

// remove leaves some files to go on with.
func (m *originModel) remove() string {
	if m.rng.IntN(2) == 0 {
		folder := m.pickInnerFolder()
		if !m.takeAway(folder) {
			return ""
		}
		return "rm -r " + originWord(folder)
	}
	if len(m.files) <= enoughFiles {
		return ""
	}
	file := m.pickFile()
	delete(m.files, file)
	return "rm " + originWord(file)
}

const enoughFiles = 4

// takeAway removes a folder with everything in it, unless too few files would be left.
func (m *originModel) takeAway(folder string) bool {
	left := maps.Clone(m.files)
	maps.DeleteFunc(left, func(file string, _ contentOrigins) bool { return strings.HasPrefix(file, folder+"/") })
	if folder == "" || len(left) < enoughFiles {
		return false
	}
	m.transfer(folder, "", true)
	return true
}

// refill removes a folder and makes it again with another file in it.
func (m *originModel) refill() string {
	folder := m.pickInnerFolder()
	if !m.takeAway(folder) {
		return ""
	}
	source := m.pickFile()
	m.folders[folder] = true
	m.files[path.Join(folder, path.Base(source))] = m.files[source]
	word := originWord(folder)
	return "rm -r " + word + "; mkdir " + word + "; cp " + originWord(source) + " " + word
}

// refuse asks for what cannot be done.
func (m *originModel) refuse() string {
	file, folder := originWord(m.pickFile()), m.pickInnerFolder()
	target, _ := m.target()
	switch m.rng.IntN(6) {
	case 0:
		return "! cp absent " + originWord(target)
	case 1:
		return "! mv absent " + originWord(target)
	case 2:
		return "! mv " + originWord(m.pickFile()) + " " + file + "/inside"
	case 3:
		return "! rm absent"
	}
	if folder == "" {
		return ""
	}
	if m.rng.IntN(2) == 0 {
		return "! rm " + originWord(folder)
	}
	return "! mv " + originWord(folder) + " " + originWord(path.Join(folder, m.name()))
}

func (m *originModel) copyOrMoveFolder() originStep {
	folder, place := m.pickInnerFolder(), m.pick(m.folders)
	if folder == "" {
		place = path.Join(place, m.name())
		m.folders[place] = true
		return originStep{"mkdir " + originWord(place), inProject(place)}
	}
	if place == folder || strings.HasPrefix(place, folder+"/") {
		return originStep{}
	}
	target := path.Join(place, path.Base(folder))
	if _, file := m.files[target]; file || m.folders[target] || m.rng.IntN(2) == 0 {
		target = path.Join(place, m.name())
		place = target
	}
	moved := m.rng.IntN(3) > 0
	m.transfer(folder, target, moved)
	if moved {
		return originStep{"mv " + originWord(folder) + " " + originWord(place), inProject(folder, target)}
	}
	return originStep{command: "cp -r " + originWord(folder) + " " + originWord(place)}
}

// transfer brings a folder to another place, or nowhere.
func (m *originModel) transfer(from, to string, leave bool) {
	for _, file := range slices.Sorted(maps.Keys(m.files)) {
		if name, inside := strings.CutPrefix(file, from+"/"); inside {
			if to != "" {
				m.files[to+"/"+name] = m.files[file]
			}
			if leave {
				delete(m.files, file)
			}
		}
	}
	for _, folder := range slices.Sorted(maps.Keys(m.folders)) {
		if name, inside := strings.CutPrefix(folder+"/", from+"/"); inside {
			if to != "" {
				m.folders[path.Join(to, name)] = true
			}
			if leave {
				delete(m.folders, folder)
			}
		}
	}
}

// pack leaves an archive for the next change to unpack. An archive does not say
// which of its files came from where.
func (m *originModel) pack() originStep {
	files := slices.DeleteFunc(slices.Sorted(maps.Keys(m.files)), func(file string) bool { return strings.HasPrefix(file, "@") })
	if len(files) == 0 {
		return originStep{}
	}
	first, second := files[m.rng.IntN(len(files))], files[m.rng.IntN(len(files))]
	kind := m.rng.IntN(3)
	if kind == 0 {
		return originStep{command: m.compress(first)}
	}
	members := slices.Compact([]string{first, second})
	create, extract, into, suffix := "tar -cf ", "tar -xf ", " -C ", ".tar"
	if kind == 1 {
		create, extract, into, suffix = "zip -q ", "unzip -qo ", " -d ", ".zip"
	}
	archive, place := path.Join(m.pick(m.folders), m.name()+suffix), m.pick(m.folders)
	from := m.files[first] | m.files[second]
	m.files[archive] = from
	m.unpack = func() string {
		for _, member := range members {
			m.put(path.Join(place, member), from)
		}
		return extract + originWord(archive) + into + originWord(place)
	}
	return originStep{create + originWord(archive) + " " + strings.Join(members, " "), inProject(archive)}
}

func (m *originModel) compress(file string) string {
	archive, from := file+".gz", m.files[file]
	if _, there := m.files[archive]; there {
		return ""
	}
	delete(m.files, file)
	m.files[archive] = from
	m.unpack = func() string {
		delete(m.files, archive)
		m.files[file] = from
		return "gunzip " + archive
	}
	return "gzip " + file
}

func (m *originModel) add() string {
	file := m.pickFile()
	git, name := originRepository(file)
	if git == "" {
		return ""
	}
	m.store |= m.files[file]
	m.indexed[file] = true
	return git + " add " + name
}

// restore edits a file first, so that Git has something to do.
func (m *originModel) restore() string {
	file := m.pick(m.indexed)
	git, name := originRepository(file)
	command := git + " restore " + name
	if _, there := m.files[file]; there {
		command = "echo edited >> " + originWord(file) + "; " + command
	}
	m.put(file, m.store)
	return command
}

// put places a file and the folders it needs.
func (m *originModel) put(file string, from contentOrigins) {
	m.files[file] = from
	for dir := path.Dir(file); !m.folders[dir]; dir = path.Dir(dir) {
		m.folders[dir] = true
	}
}

// originRepository is the Git command for the work tree of a file, and the name
// of the file in it. It is empty for a file in neither tree.
func originRepository(file string) (command, name string) {
	if name, second := strings.CutPrefix(file, secondTree+"/"); second {
		return "git -C " + originWord(secondTree), name
	}
	if strings.HasPrefix(file, "@scratch/") {
		return "", ""
	}
	return "git", file
}

func originWord(file string) string {
	if name, scratch := strings.CutPrefix(file, "@scratch"); scratch {
		return `"$scratch` + name + `"`
	}
	return file
}

// target is a file that may be there already.
func (m *originModel) target() (file string, there bool) {
	if m.rng.IntN(2) == 0 {
		return m.pickFile(), true
	}
	return path.Join(m.pick(m.folders), m.name()), false
}

// name is new, so that no path is once a file and once a folder.
func (m *originModel) name() string {
	m.named++
	return fmt.Sprintf("n%d", m.named)
}

func (m *originModel) pickFile() string {
	files := slices.Sorted(maps.Keys(m.files))
	return files[m.rng.IntN(len(files))]
}

func (m *originModel) pick(from map[string]bool) string {
	names := slices.Sorted(maps.Keys(from))
	return names[m.rng.IntN(len(names))]
}

// pickInnerFolder leaves out the roots, which no operation takes away.
func (m *originModel) pickInnerFolder() string {
	inner := maps.Clone(m.folders)
	for _, root := range []string{".", "@scratch", secondTree} {
		delete(inner, root)
	}
	if len(inner) == 0 {
		return ""
	}
	return m.pick(inner)
}
