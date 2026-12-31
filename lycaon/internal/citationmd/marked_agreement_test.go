package citationmd

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// markedFixture records rendered links and the host's candidate links. The host
// also recognizes some bare www forms because removing a control marker can
// expose a link that Marked would leave as text in the original source.
type markedFixture struct {
	Name            string   `json:"name"`
	Source          string   `json:"source"`
	Links           []string `json:"links"`
	HostLinks       []string `json:"host_links"`
	Code            []string `json:"code"`
	KnownDivergence string   `json:"known_divergence"`
}

func TestMarkedAgreement(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/marked-agreement.json")
	testutil.FailErr(t, "read fixtures", err)
	var fixtures []markedFixture
	testutil.FailErr(t, "decode fixtures", json.Unmarshal(raw, &fixtures))
	for _, fixture := range fixtures {
		t.Run(fixture.Name, func(t *testing.T) {
			t.Parallel()
			doc := Parse(fixture.Source, Options{})
			links := []string{}
			for _, o := range doc.Occurrences {
				if o.Kind == KindWebLink {
					links = append(links, o.Link.Destination)
				}
			}
			// A bracket closing a bare URL renders inside marked's link; the host
			// validates the URL meant and rewrites the display to match.
			expected := fixture.Links
			if fixture.HostLinks != nil {
				expected = fixture.HostLinks
			}
			want := []string{}
			for _, link := range expected {
				// Any open bracket on the line before the URL counts.
				if strings.Contains(fixture.Source, "[") && strings.HasSuffix(link, "]") && !strings.Contains(link, "[") {
					link = strings.TrimSuffix(link, "]")
				}
				want = append(want, link)
			}
			if !reflect.DeepEqual(links, want) {
				t.Fatalf("candidate links = %q, want %q", links, want)
			}
			for _, o := range doc.Occurrences {
				if o.Kind == KindCitation && overlapsLiteralZone(doc, o.Node) {
					t.Fatalf("citation %q (%+v) overlaps a literal zone %+v", o.Token, o.Node, doc.Zones)
				}
			}
			if fixture.KnownDivergence != "" {
				assertDivergentHostCitation(t, fixture, doc)
				return
			}
			for _, code := range fixture.Code {
				if !inLiteralZone(doc, code) {
					t.Fatalf("code %q is outside the literal zones %+v", code, doc.Zones)
				}
			}
		})
	}
}

func assertDivergentHostCitation(t *testing.T, fixture markedFixture, doc Document) {
	t.Helper()
	const wantBracketed = "[read#9]"
	idx := strings.Index(fixture.Source, wantBracketed)
	if idx < 0 {
		t.Fatalf("divergent fixture %q has no expected host citation %s", fixture.Name, wantBracketed)
	}
	wantNode := Span{Start: idx, End: idx + len(wantBracketed)}
	wantSpan := Span{Start: idx + 1, End: idx + len(wantBracketed) - 1}
	var citations []Occurrence
	for _, o := range doc.Occurrences {
		if o.Kind == KindCitation {
			citations = append(citations, o)
		}
	}
	if len(citations) != 1 {
		t.Fatalf("divergent fixture %q citations = %+v, want 1 (%s at %+v)", fixture.Name, citations, wantBracketed, wantSpan)
	}
	got := citations[0]
	if got.Token != "read#9" || got.Span != wantSpan || got.Node != wantNode {
		t.Fatalf("divergent fixture %q citation = (token=%q span=%+v node=%+v), want (token=%q span=%+v node=%+v)",
			fixture.Name, got.Token, got.Span, got.Node, "read#9", wantSpan, wantNode)
	}
	if fixture.Name == "list fence, line outside the item" {
		for _, code := range []string{"code", "a"} {
			if !inLiteralZone(doc, code) {
				t.Fatalf("code %q is outside the literal zones %+v", code, doc.Zones)
			}
		}
	}
}

func overlapsLiteralZone(doc Document, span Span) bool {
	for _, zone := range doc.Zones {
		if zone.Kind == ZoneLink || zone.Kind == ZoneAutolink {
			continue
		}
		if span.Start < zone.Span.End && zone.Span.Start < span.End {
			return true
		}
	}
	return false
}

func TestMarkedAgreementSameTokenInCodeAndProse(t *testing.T) {
	t.Parallel()

	source := "```\n[read#9]\n```\noutside [read#9]\n"
	doc := Parse(source, Options{})
	proseIdx := strings.LastIndex(source, "[read#9]")
	wantNode := Span{Start: proseIdx, End: proseIdx + len("[read#9]")}
	wantSpan := Span{Start: proseIdx + 1, End: proseIdx + len("[read#9]") - 1}

	var citations []Occurrence
	for _, o := range doc.Occurrences {
		if o.Kind == KindCitation {
			citations = append(citations, o)
		}
	}
	if len(citations) != 1 {
		t.Fatalf("citations = %+v, want 1 prose occurrence", citations)
	}
	if citations[0].Token != "read#9" || citations[0].Span != wantSpan || citations[0].Node != wantNode {
		t.Fatalf("citation = (token=%q span=%+v node=%+v), want prose (token=%q span=%+v node=%+v)",
			citations[0].Token, citations[0].Span, citations[0].Node, "read#9", wantSpan, wantNode)
	}
	if overlapsLiteralZone(doc, citations[0].Node) {
		t.Fatalf("prose citation %+v overlaps literal zones %+v", citations[0].Node, doc.Zones)
	}
}

func inLiteralZone(doc Document, code string) bool {
	for _, zone := range doc.Zones {
		text := doc.Source[zone.Span.Start:zone.Span.End]
		if zone.Kind != ZoneLink && zone.Kind != ZoneAutolink && strings.Contains(stripContainerMarkup(text), code) {
			return true
		}
	}
	return false
}

func stripContainerMarkup(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimLeft(line, "> \t")
	}
	return strings.Join(lines, "\n")
}
