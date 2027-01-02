package library

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/google/osv-scalibr/enricher"
	"github.com/google/osv-scalibr/enricher/vulnmatch/osvutil"
	"github.com/google/osv-scalibr/extractor"
	"github.com/google/osv-scalibr/inventory"

	"github.com/lycaon/lycaon/internal/scan"
)

// advisoryMatcher asks the library for the advisories of one ecosystem at a
// time, because the library reports a database it could not load only as text.
// The files of such an ecosystem are unread: nothing in them was checked.
type advisoryMatcher struct {
	enricher.Enricher
	subject   scan.DiagnosticSubject
	unchecked unreadFiles
}

func (m *advisoryMatcher) Enrich(ctx context.Context, input *enricher.ScanInput, found *inventory.Inventory) error {
	ecosystems := map[string][]*extractor.Package{}
	for _, pkg := range found.Packages {
		name := string(osvutil.ParsePackage(pkg).Ecosystem.Ecosystem)
		ecosystems[name] = append(ecosystems[name], pkg)
	}
	var failures []error
	for _, name := range slices.Sorted(maps.Keys(ecosystems)) {
		part := inventory.Inventory{Packages: ecosystems[name]}
		err := m.Enricher.Enrich(ctx, input, &part)
		found.PackageVulns = append(found.PackageVulns, part.PackageVulns...)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return err
		}
		failures = append(failures, err)
		reason := scan.DiagnosticExcerpt(m.subject, []byte("the advisories for "+name+" could not be loaded: "+err.Error()))
		for _, pkg := range part.Packages {
			m.unchecked.add(unreadFile{path: pkg.Location.PathOrEmpty(), reader: name}, reason)
			for _, related := range pkg.Location.Related {
				if related.File != nil {
					m.unchecked.add(unreadFile{path: related.File.Path, reader: name}, reason)
				}
			}
		}
	}
	// A scan that could check nothing did not happen, and its files stay owed.
	if len(failures) == len(ecosystems) {
		return errors.Join(failures...)
	}
	return nil
}
