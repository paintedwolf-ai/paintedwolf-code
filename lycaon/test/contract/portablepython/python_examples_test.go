package portablepython

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythoncatalog"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// pythonExampleInputs are the files the shipped examples open, each taken from
// the fixture beside it.
var pythonExampleInputs = map[string]string{
	"photo.jpg":     "py10/exif_orient6.jpg",
	"chart.png":     "py10/sample.png",
	"upload.bin":    "py10/sample.png",
	"input.docx":    "py10/input_report.docx",
	"config.yaml":   "py11/dup_keys.yaml",
	"change.diff":   "py11/sample.diff",
	"legacy.xls":    "py11/legacy.xls",
	"main.tf":       "py11_native/main.tf",
	"ss.txt":        "py12/ss_linux.txt",
	"dig.txt":       "py12/dig_output.txt",
	"netstat.txt":   "py12/netstat_macos.txt",
	"access.log":    "py12/access_clf.log",
	"capture.pcap":  "py12/timeline.pcap",
	"answer.bin":    "py12/dns_answer.bin",
	"example.zone":  "py12/example.zone",
	"cert.pem":      "py12/leaf.pem",
	"before.log":    "py12/logs_before.txt",
	"after.log":     "py12/logs_after.txt",
	"artifact.elf":  "py12/sample_amd64.elf",
	"session.har":   "py12/sample.har",
	"app.log.1.gz":  "py12/app.log.1.gz",
	"app.log.2.bz2": "py12/app.log.2.bz2",
}

// pythonExampleText are the short inputs no fixture holds in the columns or
// keys the examples read.
var pythonExampleText = map[string]string{
	"legacy.txt":     "Le caf\xe9 de la gare a \xe9t\xe9 r\xe9nov\xe9 \xe0 No\xebl. Les \xe9l\xe8ves pr\xe9f\xe8rent la cr\xe8me br\xfbl\xe9e, m\xeame si le prix a doubl\xe9 : 12 \x80 l\x92unit\xe9.\n",
	"feed.xml":       `<feed xmlns="urn:example"><item>one</item><item>two</item></feed>`,
	"users.csv":      "id,name\nu1,Ada\nu2,Grace\nu3,Ada\n",
	"events.jsonl":   "{\"user_id\": \"u1\", \"amount\": 2.5}\n{\"user_id\": \"u1\", \"amount\": 4}\n{\"user_id\": \"u3\", \"amount\": 1}\n",
	"app.properties": "db.url=jdbc:example\n",
	"app.log":        "[2026-01-01T00:00:00Z] status=200 elapsed_ms=12.5\nunstructured line\n",
	"orders.csv":     "region_id,amount\nr1,10\nr1,5\nr2,7\n",
	"lookup.csv":     "region_id,region\nr1,North\nr2,South\n",
}

// pythonExampleResults check, after an example has run, that it holds what its
// title promises. inputs replaces files for that run.
var pythonExampleResults = map[string][]struct {
	inputs map[string]string
	check  string
}{
	"python-dateutil": {{check: `assert (quarter_start, quarter_end) == (datetime(2026, 4, 1), datetime(2026, 6, 30)), (quarter_start, quarter_end)`}},
	"pillow": {{check: `
assert (source_format, size) == ('JPEG', (60, 40)), (source_format, size)
thumb = Image.open('thumb.png')
assert (thumb.format, thumb.size) == ('PNG', (320, 240)), thumb
# EXIF orientation 6 asks for a quarter turn clockwise.
with Image.open('photo.jpg') as im:
    upright = im.transpose(Image.Transpose.ROTATE_270).resize((320, 240), Image.Resampling.LANCZOS)
    stored = im.resize((320, 240), Image.Resampling.LANCZOS)
assert out.tobytes() == upright.tobytes() != stored.tobytes()`}},
	"python-docx": {{check: `assert text and Document('output.docx').tables[0].cell(1, 1).text == 'Updated'`}},
	"python-pptx": {{check: `
shapes = Presentation('deck.pptx').slides[0].shapes
assert shapes.title.text and any(s.has_chart for s in shapes) and any(hasattr(s, 'image') for s in shapes)`}},
	"pypdf-merge-pdf": {{check: `
from pypdf import PdfReader
texts = [[p.extract_text().strip() for p in PdfReader(name).pages] for name in ('merged.pdf', 'reordered.pdf')]
assert texts == [['part1.pdf', 'part2.pdf'], ['part2.pdf', 'part1.pdf']], texts`}},
	"reportlab": {{check: `
from pypdf import PdfReader
assert 'Zurich' in PdfReader('report.pdf').pages[0].extract_text()
assert 'Zurich' in PdfReader('label.pdf').pages[0].extract_text()`}},
	"pygments":     {{check: `assert tokens and '<span' in html`}},
	"sqlite3-join": {{check: `assert sorted(totals) == [('Ada', 1.0), ('Ada', 6.5)], totals`}},
	"unidiff":      {{check: `assert hunks == [('src/config.py', 1, 4, 1, 5), ('src/config.py', 10, 2, 11, 2)], hunks`}},
	"sqlparse":     {{check: `assert len(stmts) == 2 and formatted[0].startswith('SELECT') and '\n' in formatted[0], formatted`}},
	"icalendar":    {{check: `assert parsed == [('Review', ev.decoded('dtstart'), ['WEEKLY'])], parsed`}},
	"tabulate":     {{check: `assert '|' in md and '+' in grid`}},
	"tinycss2":     {{check: `assert (media.at_keyword, custom) == ('media', {'--x': '"a;b"'}), custom`}},
	"jc-diagnostics": {{check: `
assert rows and ans and logs
assert sorted({r['state'] for r in netstat}) == ['CLOSE_WAIT', 'ESTABLISHED', 'LISTEN'], netstat`}},
	"dpkt-capture": {
		{check: `assert len(timeline) > 1 and timeline == sorted(timeline), timeline`},
		{inputs: map[string]string{"capture.pcap": "py12/timeline.pcapng"}, check: `assert len(timeline) > 1 and timeline == sorted(timeline), timeline`},
	},
	"dnspython-offline": {
		{check: `assert rcode == 'NOERROR' and names`},
		{inputs: map[string]string{"answer.bin": "py12/dns_nxdomain.bin"}, check: `assert rcode == 'NXDOMAIN'`},
	},
	"asn1crypto-cert": {
		{check: `
assert pem.detect(Path('cert.pem').read_bytes())
assert subject and issuer and not_before < not_after and len(spki_sha256) == 64`},
		{inputs: map[string]string{"cert.pem": "py12/leaf.der"}, check: `
assert not pem.detect(Path('cert.pem').read_bytes())
assert subject and issuer and not_before < not_after and len(spki_sha256) == 64`},
	},
	"har-timing-json": {{check: `
assert redirects == [(302, 'https://127.0.0.1:9/start', 'https://127.0.0.1:9/final')], redirects
assert totals == [51.0, 166.0, 311.0], totals`}},
	"rotated-compressed-logs": {
		{check: `
assert sorted(logs) == ['app.log.1.gz', 'app.log.2.bz2'], logs
assert all(data and not truncated for data, truncated in logs.values()), logs`},
		{inputs: map[string]string{"app.log.1.gz": "py12/expand_bomb.log.gz"}, check: `
data, truncated = logs['app.log.1.gz']
assert (len(data), truncated) == (65536, True), (len(data), truncated)`},
	},
	"numpy-numeric": {{check: `assert np.allclose(residual, 0)`}},
}

// Every example the pack declares is offered by the installed image and runs
// there exactly as help prints it, with the result its title promises.
func TestShippedPythonExamplesRunAsPrinted(t *testing.T) {
	svc := newPY10Service(t, "")
	inputs := t.TempDir()
	for name, fixture := range pythonExampleInputs {
		data, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(fixture)))
		contractcheck.FailErr(t, "read fixture "+fixture, err)
		contractcheck.FailErr(t, "stage "+name, os.WriteFile(filepath.Join(inputs, name), data, 0o644))
	}
	for name, text := range pythonExampleText {
		contractcheck.FailErr(t, "stage "+name, os.WriteFile(filepath.Join(inputs, name), []byte(text), 0o644))
	}
	runPY10Code(t, svc, inputs, "example-pdf-inputs", `
from fpdf import FPDF
for name in ('report.pdf', 'part1.pdf', 'part2.pdf'):
    pdf = FPDF()
    pdf.add_page()
    pdf.set_font('helvetica', size=12)
    pdf.cell(0, 10, name, link='https://example.com/' + name)
    pdf.output(name)
`)

	for _, example := range pythoncatalog.OnDemandExamples() {
		t.Run(example.ID, func(t *testing.T) {
			ws := t.TempDir()
			contractcheck.FailErr(t, "copy example inputs", os.CopyFS(ws, os.DirFS(inputs)))
			help := runTargetedHelpQuery(t, svc, ws, "help-"+example.ID, example.ID)
			if !strings.Contains(help, "```python\n"+example.Snippet+"\n```") {
				t.Fatalf("the installed image does not offer the example:\n%s", help)
			}
			results := pythonExampleResults[example.ID]
			if len(results) == 0 {
				runPY10Code(t, svc, ws, "example-"+example.ID, example.Snippet)
			}
			for i, want := range results {
				for name, fixture := range want.inputs {
					data, err := os.ReadFile(filepath.Join("testdata", filepath.FromSlash(fixture)))
					contractcheck.FailErr(t, "read fixture "+fixture, err)
					contractcheck.FailErr(t, "stage "+name, os.WriteFile(filepath.Join(ws, name), data, 0o644))
				}
				runPY10Code(t, svc, ws, fmt.Sprintf("example-%s-%d", example.ID, i), example.Snippet+"\n"+want.check)
			}
		})
	}
}
