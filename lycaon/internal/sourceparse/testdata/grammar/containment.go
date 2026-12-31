package grammar

import (
	"fmt"
	"github.com/lycaon/lycaon/internal/filekind"
	"slices"
	"strings"
	"testing"
)

// Containment publishes one fixed SQL recipe and independent byte-range
// expectations for either direct parents or the whole grammar ancestry.
func Containment(t *testing.T, files map[string]string, recursive bool) (string, string) {
	t.Helper()
	var languages, markers []string
	expected := map[string]string{}
	for _, s := range Samples {
		languages = append(languages, s.Lang)
		path := s.Lang + "/" + s.Path
		src := files[path]
		mark, ok := Spans[s.Lang]
		start := strings.LastIndex(src, mark.Text)
		if !ok || start < 0 || strings.ContainsAny(s.Lang+mark.Kind, "'\"$\x60") {
			t.Fatalf("invalid witness for %s", path)
		}
		markers = append(markers, fmt.Sprintf("('%s','%s',%d)", s.Lang, mark.Kind, start))
		expected[s.Lang] = fmt.Sprintf("%s|%s|%s|%d|%d", s.Lang, path, mark.Kind, start, start+len(mark.Text))
	}
	slices.Sort(languages)
	if !slices.Equal(languages, filekind.SupportedLanguages()) {
		t.Fatalf("grammar obligations drifted: %v", languages)
	}
	var ordered []string
	for _, lang := range languages {
		ordered = append(ordered, expected[lang])
	}
	want := strings.Join(ordered, "\n") + "\n"
	cte := "WITH RECURSIVE markers(lang,kind,start_byte) AS (VALUES " + strings.Join(markers, ",") + ") "
	selectNodes :=
		"SELECT n.lang,n.path,n.kind,n.start_byte,n.end_byte,n.parent_id FROM nodes n JOIN markers m ON n.lang=m.lang AND n.kind=m.kind AND n.start_byte=m.start_byte " +
			"JOIN nodes p ON p.id=n.parent_id WHERE p.path=n.path AND p.start_byte<=n.start_byte AND p.end_byte>=n.end_byte"
	if recursive {
		return cte + ", ancestors(lang,path,kind,start_byte,end_byte,parent) AS (" + selectNodes +
			" UNION SELECT a.lang,a.path,a.kind,a.start_byte,a.end_byte,p.parent_id FROM ancestors a JOIN nodes p ON a.parent=p.id " +
			"WHERE a.path=p.path AND p.start_byte<=a.start_byte AND p.end_byte>=a.end_byte) " +
			"SELECT lang,path,kind,start_byte,end_byte FROM ancestors WHERE parent IS NULL ORDER BY lang", want
	}
	return cte + "SELECT lang,path,kind,start_byte,end_byte FROM (" + selectNodes + ") ORDER BY lang", want
}
