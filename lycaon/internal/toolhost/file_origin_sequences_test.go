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
	"github.com/lycaon/lycaon/internal/testutil"
)

// After any sequence of operations each file has the origins of everything that
// went into it, and no other. The same sequence runs with one operation in a
// command, with three, and with all.
func TestEveryFileHasTheOriginsOfItsContent(t *testing.T) {
	const sequences, length = 24, 12
	for seed := range uint64(sequences) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			model := newOriginModel(rand.New(rand.NewPCG(seed, 0)))
			var steps []string
			var expected []map[string]string
			for range length {
				steps = append(steps, model.next())
				expected = append(expected, model.origins())
			}
			for _, together := range []int{1, 3, length} {
				f := originFixture(t)
				runOriginCommand(t, f, `git init -q; git add local.txt sub/page.txt; git commit -q -m start; git worktree add -q "$scratch/copy"`)
				for start := 0; start < length; start += together {
					end := min(start+together, length)
					runOriginCommand(t, f, strings.Join(steps[start:end], "; "))
					want := expected[end-1]
					if there, planned := originFiles(t, f), slices.Sorted(maps.Keys(want)); !slices.Equal(there, planned) {
						t.Fatalf("the files are\n%v, want\n%v", there, planned)
					}
					assertFileOrigins(t, f, want)
					if t.Failed() {
						t.Fatalf("%d in a command, after:\n%s", together, strings.Join(steps[:end], "\n"))
					}
				}
			}
		})
	}
}

func runOriginCommand(t *testing.T, f *programtest.Fixture, source string) {
	t.Helper()
	raw, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run "+source, err)
	if out := decodeProgramOutcome(t, raw); out.Status != 0 {
		t.Fatalf("%s: status %d, stderr %q", source, out.Status, out.Stderr)
	}
}

// originFiles lists the files by the path that origins are recorded under.
func originFiles(t *testing.T, f *programtest.Fixture) []string {
	t.Helper()
	var files []string
	for prefix, root := range map[string]string{"": f.Dir, "@scratch": f.ScratchDir} {
		testutil.FailErr(t, "list the files", fs.WalkDir(os.DirFS(root), ".", func(name string, entry fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case path.Base(name) == ".git" && entry.IsDir():
				return fs.SkipDir
			case path.Base(name) != ".git" && !entry.IsDir():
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

// next makes one change that is possible now, and returns its command.
func (m *originModel) next() string {
	if unpack := m.unpack; unpack != nil {
		m.unpack = nil
		return unpack()
	}
	for {
		var command string
		switch m.rng.IntN(12) {
		case 0, 1, 2:
			command = m.write()
		case 3, 4:
			command = m.copyOrMoveFile()
		case 5:
			command = m.remove()
		case 6, 7:
			command = m.copyOrMoveFolder()
		case 8:
			command = m.add()
		case 9, 10:
			command = m.pack()
		default:
			command = m.restore()
		}
		if command != "" {
			return command
		}
	}
}

func (m *originModel) write() string {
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
		return ""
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
	return command + redirect + originWord(target)
}

func (m *originModel) copyOrMoveFile() string {
	source := m.pickFile()
	target, _ := m.target()
	place := target
	if m.rng.IntN(3) == 0 {
		place = m.pick(m.folders)
		target = path.Join(place, path.Base(source))
	}
	if source == target || m.folders[target] {
		return ""
	}
	m.files[target] = m.files[source]
	if m.rng.IntN(2) == 0 {
		return "cp " + originWord(source) + " " + originWord(place)
	}
	delete(m.files, source)
	return "mv " + originWord(source) + " " + originWord(place)
}

// remove leaves some files to go on with.
func (m *originModel) remove() string {
	const enough = 4
	if folder := m.pickInnerFolder(); folder != "" && m.rng.IntN(2) == 0 {
		left := maps.Clone(m.files)
		maps.DeleteFunc(left, func(file string, _ contentOrigins) bool { return strings.HasPrefix(file, folder+"/") })
		if len(left) < enough {
			return ""
		}
		m.transfer(folder, "", true)
		return "rm -r " + originWord(folder)
	}
	if len(m.files) <= enough {
		return ""
	}
	file := m.pickFile()
	delete(m.files, file)
	return "rm " + originWord(file)
}

func (m *originModel) copyOrMoveFolder() string {
	folder, place := m.pickInnerFolder(), m.pick(m.folders)
	if folder == "" {
		place = path.Join(place, m.name())
		m.folders[place] = true
		return "mkdir " + originWord(place)
	}
	if place == folder || strings.HasPrefix(place, folder+"/") {
		return ""
	}
	target := path.Join(place, path.Base(folder))
	if _, file := m.files[target]; file || m.folders[target] || m.rng.IntN(2) == 0 {
		target = path.Join(place, m.name())
		place = target
	}
	moved := m.rng.IntN(3) > 0
	m.transfer(folder, target, moved)
	if moved {
		return "mv " + originWord(folder) + " " + originWord(place)
	}
	return "cp -r " + originWord(folder) + " " + originWord(place)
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
func (m *originModel) pack() string {
	files := slices.DeleteFunc(slices.Sorted(maps.Keys(m.files)), func(file string) bool { return strings.HasPrefix(file, "@") })
	if len(files) == 0 {
		return ""
	}
	first, second := files[m.rng.IntN(len(files))], files[m.rng.IntN(len(files))]
	kind := m.rng.IntN(3)
	if kind == 0 {
		return m.compress(first)
	}
	members := slices.Compact([]string{first, second})
	create, extract, into, suffix := "tar cf ", "tar xf ", " -C ", ".tar"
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
	return create + originWord(archive) + " " + strings.Join(members, " ")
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
