package library

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/osv-scalibr/extractor/filesystem"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/nugetcpm"
	fslist "github.com/google/osv-scalibr/extractor/filesystem/list"
	"github.com/google/osv-scalibr/plugin"
	pluginconfig "github.com/google/osv-scalibr/plugin/config"

	"github.com/lycaon/lycaon/pkg/api"
)

// dependencyFiles accounts for the files one dependency scan considered. The
// library knows which of them it has a reader for, also where that reader is
// not part of the scan, so the host keeps no list of manifest names.
type dependencyFiles struct {
	enabled, unused []filesystem.Extractor
	// considered are slash-separated paths below the scan root.
	considered []string
	// locks are the files for readers of lockedLanguages, unmatched those that
	// only an unused reader takes.
	locks, unmatched []dependencyFile
}

type dependencyFile struct{ path, reader string }

func newDependencyFiles(plugins []plugin.Plugin, cfg *pluginconfig.PluginConfig) (*dependencyFiles, error) {
	files := &dependencyFiles{}
	used := map[string]bool{}
	for _, enabled := range plugins {
		if extractor, reads := enabled.(filesystem.Extractor); reads {
			files.enabled = append(files.enabled, extractor)
			used[extractor.Name()] = true
		}
	}
	// The library files its readers of secrets and of tool settings under
	// source code too; neither names a dependency.
	readers := maps.Clone(fslist.SourceCode)
	for _, other := range []fslist.InitMap{fslist.Secrets, fslist.MiscSource} {
		maps.DeleteFunc(readers, func(name string, _ []fslist.InitFn) bool { _, found := other[name]; return found })
	}
	for name, create := range readers {
		if used[name] {
			continue
		}
		for _, newReader := range create {
			extractor, err := newReader(cfg)
			if err != nil {
				return nil, err
			}
			files.unused = append(files.unused, extractor)
		}
	}
	slices.SortFunc(files.unused, func(a, b filesystem.Extractor) int { return cmp.Compare(a.Name(), b.Name()) })
	return files, nil
}

// observe notes one file or folder on the library's walk and leaves the choice
// of its readers to the library.
func (d *dependencyFiles) observe(file filesystem.FileAPI) []filesystem.Extractor {
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		return nil
	}
	d.considered = append(d.considered, file.Path())
	wants := func(extractor filesystem.Extractor) bool { return extractor.FileRequired(file) }
	if i := slices.IndexFunc(d.enabled, wants); i >= 0 {
		if reader := d.enabled[i].Name(); languageOf(reader, lockedLanguage.lockReaders) >= 0 {
			d.locks = append(d.locks, dependencyFile{file.Path(), reader})
		}
		return nil
	}
	if i := slices.IndexFunc(d.unused, wants); i >= 0 {
		d.unmatched = append(d.unmatched, dependencyFile{file.Path(), d.unused[i].Name()})
	}
	return nil
}

// gaps names the files that no reader of the scan takes, except manifests whose
// own lock file was read: it holds the same dependencies with their versions.
// unread are the gaps of the files that have a reader.
func (d *dependencyFiles) gaps(unread []api.ScanWarning) []api.ScanWarning {
	lost := map[string]bool{}
	for _, gap := range unread {
		lost[gap.File] = true
	}
	locks := slices.DeleteFunc(slices.Clone(d.locks), func(lock dependencyFile) bool { return lost[lock.path] })
	resolved := func(file dependencyFile) bool {
		language := languageOf(file.reader, lockedLanguage.manifestReaders)
		return language >= 0 && slices.ContainsFunc(locks, func(lock dependencyFile) bool {
			return languageOf(lock.reader, lockedLanguage.lockReaders) == language && below(file.path, lock.path)
		})
	}
	open := slices.DeleteFunc(slices.Clone(d.unmatched), resolved)
	// Shared .NET versions name no dependency of their own: the projects below use them.
	shared := func(file dependencyFile) bool {
		if file.reader != nugetcpm.Name {
			return false
		}
		uses := func(project dependencyFile) bool { return isDotnetProject(project) && below(project.path, file.path) }
		return slices.ContainsFunc(d.unmatched, uses) && !slices.ContainsFunc(open, uses)
	}
	gaps := &unreadFiles{}
	for _, file := range open {
		if !shared(file) {
			gaps.add(unreadFile{path: file.path}, "this scan has no reader for this kind of dependency file ("+file.reader+")")
		}
	}
	return gaps.gaps()
}

// below reports whether file lies in the folder of anchor or under it.
func below(file, anchor string) bool {
	folder := path.Dir(anchor)
	return folder == "." || strings.HasPrefix(file, folder+"/")
}
