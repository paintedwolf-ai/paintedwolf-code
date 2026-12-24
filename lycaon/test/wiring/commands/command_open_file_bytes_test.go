package commands

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

// Every way a command writes a file leaves the same bytes in a project file,
// which the editor owns, as in a scratch copy, which it does not.
func TestCommandsWriteOpenFilesLikeClosedOnes(t *testing.T) {
	const text = "name: old\nnote: Grüße 😀\nlast: 1\n"
	commands := map[string]string{
		"sed":     "sed -i s/e/E/ FILE",
		"write":   `printf 'new\r\ntext\n' > FILE`,
		"append":  `printf 'last\r\n' >> FILE`,
		"convert": "iconv -f FROM -t TO -o FILE FILE",
		"sort":    "sort -r -o FILE FILE",
	}
	charset := map[string]string{textfile.UTF8: "UTF-8", textfile.UTF8BOM: "UTF-8", textfile.UTF16LEBOM: "UTF-16", textfile.UTF16BEBOM: "UTF-16"}
	for _, encoding := range testutil.SelfIdentifyingTextEncodings() {
		t.Run(encoding, func(t *testing.T) {
			to := "UTF-16"
			if charset[encoding] == to {
				to = "UTF-8"
			}
			raw := testutil.EncodeTextFixture(t, text, encoding)
			var files, program []string
			for name, command := range commands {
				if name == "sort" && charset[encoding] == "UTF-16" {
					continue // its byte order leaves no text
				}
				file := name + ".txt"
				files = append(files, file)
				program = append(program, fmt.Sprintf(`cp %[1]s "$TMPDIR/%[1]s"`, file))
				for _, target := range []string{file, `"$TMPDIR/` + file + `"`} {
					program = append(program, strings.NewReplacer("FILE", target, "FROM", charset[encoding], "TO", to).Replace(command))
				}
				program = append(program, fmt.Sprintf(`cmp %[1]s "$TMPDIR/%[1]s"`, file))
			}
			s := newProgramHost(t).program(t, strings.Join(program, " &&\n"), "")
			for _, file := range files {
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(s.dir, file), raw, 0o644))
			}
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if outcome := s.outcome(t, "program-1"); outcome.Status != 0 {
				t.Errorf("the files differ: %+v", outcome)
			}
			for _, file := range files {
				got, err := os.ReadFile(filepath.Join(s.dir, file))
				testutil.FailErr(t, "read "+file, err)
				if bytes.Equal(got, raw) {
					t.Errorf("%s did not change", file)
				}
			}
		})
	}
}
