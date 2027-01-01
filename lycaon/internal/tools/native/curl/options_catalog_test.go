package curl

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every option that the catalog lets through changes the request or is refused
// with a reason. One that curl would accept and leave unread must say here why
// it means nothing.
func TestCurlReadsEveryOptionOfItsCatalog(t *testing.T) {
	meaningless := map[string]string{
		"-g":                  "the URL is always taken as written, never as a pattern",
		"--no-progress-meter": "no progress meter is ever shown",
	}
	spec, ok, err := commandprogram.ResolveCommand(commandprogram.Fields{{Value: "curl"}})
	testutil.FailErr(t, "find curl in the catalog", err)
	if !ok {
		t.Fatal("the catalog has no curl")
	}
	read := func(words ...string) (options, error) {
		fields := commandprogram.Fields{{Value: "curl"}}
		for _, word := range append(words, "http://example.test/folder/file.txt") {
			fields = append(fields, commandprogram.Field{Value: word})
		}
		bound, err := commandprogram.CatalogBinder{}.Bind(spec, fields)
		testutil.FailErr(t, "bind curl options", err)
		return parseOptions(bound)
	}
	plain, err := read()
	testutil.FailErr(t, "read a plain request", err)
	for _, form := range spec.Forms {
		option := form.Spellings[0]
		attempts := [][]string{{option}}
		if form.Arity > 0 {
			attempts = [][]string{{option, "1"}, {option, form.SampleValues[0]}}
		}
		matters := false
		for _, words := range attempts {
			got, err := read(words...)
			matters = matters || err != nil || !reflect.DeepEqual(got, plain)
		}
		if matters == (meaningless[option] != "") {
			t.Errorf("curl %s: read = %v, stated as meaningless = %q", option, matters, meaningless[option])
		}
	}
}
