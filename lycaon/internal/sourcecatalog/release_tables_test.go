package sourcecatalog

import (
	"regexp"
	"slices"
	"testing"
)

var createdTable = regexp.MustCompile(`CREATE TABLE IF NOT EXISTS (\w+)`)

func schemaTables(schema string) []string {
	var out []string
	for _, match := range createdTable.FindAllStringSubmatch(schema, -1) {
		out = append(out, match[1])
	}
	return out
}

// Releasing an overlay drains every table its schemas create.
func TestOverlayReleaseDrainsEveryOverlayTable(t *testing.T) {
	var released []string
	for _, release := range overlayReleaseStatements {
		released = append(released, release.table)
	}
	created := append(schemaTables(treeOverlaySchema), schemaTables(rangeSchema)...)
	slices.Sort(created)
	sortedReleased := slices.Sorted(slices.Values(released))
	if !slices.Equal(created, sortedReleased) {
		t.Fatalf("overlay tables %v, released %v", created, sortedReleased)
	}
}

