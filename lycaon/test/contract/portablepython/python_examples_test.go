package portablepython

import (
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
	"users.csv":      "id,name\nu1,Ada\nu2,Grace\n",
	"events.jsonl":   "{\"user_id\": \"u1\", \"amount\": 2.5}\n{\"user_id\": \"u1\", \"amount\": 4}\n",
	"app.properties": "db.url=jdbc:example\n",
	"app.log":        "[2026-01-01T00:00:00Z] status=200 elapsed_ms=12.5\nunstructured line\n",
	"orders.csv":     "region_id,amount\nr1,10\nr1,5\nr2,7\n",
	"lookup.csv":     "region_id,region\nr1,North\nr2,South\n",
}

// Every example the pack declares is offered by the installed image and runs
// there exactly as help prints it.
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
			runPY10Code(t, svc, ws, "example-"+example.ID, example.Snippet)
		})
	}
}
