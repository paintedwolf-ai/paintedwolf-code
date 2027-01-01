package curl

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever catalog form and value syntax names a file, a file the transfer
// reads or writes was reviewed with that access. A read shows as an outcome
// that depends on the file; a write shows on disk.
func TestCurlReviewsEveryFileTheTransferOpens(t *testing.T) {
	const name, content = "probe.bin", "probe"
	var received string
	server := fixedServer(t, func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		// A form's boundary is random and says nothing about the files read.
		_, form, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		received = string(data)
		if boundary := form["boundary"]; boundary != "" {
			received = strings.ReplaceAll(received, boundary, "boundary")
		}
		stamp(w, "text/plain")
		_, _ = io.WriteString(w, "response")
	})
	h := newHarness(t)
	opened := map[bool]int{}
	for _, form := range h.owners.spec.Forms {
		// A jar name addresses host storage, and a socket is reviewed as a
		// local service.
		if form.Arity != 1 || form.ValueRole == "jar-name" || slices.Contains(form.Spellings, "--unix-socket") {
			continue
		}
		for _, syntax := range []string{"%s", "@%s", "field@%s", "field=@%s", "field=<%s", "field=@%s;type=text/plain"} {
			words := []string{"-s", form.Spellings[0], fmt.Sprintf(syntax, name), server.URL}
			prepared, _, err := h.prepare(words...)
			if err != nil {
				continue
			}
			var outcomes []string
			wrote := false
			for _, present := range []bool{false, true} {
				entries, err := os.ReadDir(h.root)
				testutil.FailErr(t, "list root", err)
				for _, entry := range entries {
					testutil.FailErr(t, "clear root", os.RemoveAll(h.path(entry.Name())))
				}
				if present {
					h.write(name, content)
				}
				received = ""
				r := h.curl(t.Context(), words...)
				outcomes = append(outcomes, fmt.Sprintf("%d %s %q %s", r.result.Status, r.result.StopCode, received, r.stderr))
				after, err := os.ReadFile(h.path(name))
				wrote = wrote || (err == nil) != present || present && string(after) != content
			}
			if !wrote && outcomes[0] == outcomes[1] {
				continue
			}
			opened[wrote]++
			if want := (commandprogram.PathTarget{Path: name, Write: wrote}); !slices.Contains(prepared.Review.PathTargets, want) {
				t.Errorf("%v opened its file (write %v) but review names %+v", words, wrote, prepared.Review.PathTargets)
			}
		}
	}
	if opened[false] == 0 || opened[true] == 0 {
		t.Fatalf("no form exercised both accesses: %v", opened)
	}
}
