package library

import (
	"cmp"
	"maps"
	"slices"

	"github.com/google/osv-scalibr/extractor/filesystem"
	fslist "github.com/google/osv-scalibr/extractor/filesystem/list"
	"github.com/google/osv-scalibr/plugin"
	pluginconfig "github.com/google/osv-scalibr/plugin/config"
)

// dependencyFiles accounts for the files one dependency scan considered. The
// library knows which of them it has a reader for, also where that reader is
// not part of the scan, so the host keeps no list of manifest names.
type dependencyFiles struct {
	enabled, unused []filesystem.Extractor
	// considered are slash-separated paths below the scan root.
	considered []string
	unread     unreadFiles
}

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
	if slices.ContainsFunc(d.enabled, wants) {
		return nil
	}
	if i := slices.IndexFunc(d.unused, wants); i >= 0 {
		d.unread.add(unreadFile{path: file.Path()}, "this scan has no reader for this kind of dependency file ("+d.unused[i].Name()+")")
	}
	return nil
}
