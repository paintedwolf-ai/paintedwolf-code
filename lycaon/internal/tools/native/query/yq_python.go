package query

import (
	"cmp"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
)

// pythonYqFlags are spellings only python yq (jq over YAML) has. Any of them
// selects that dialect; every other yq invocation is mikefarah yq v4. The
// spellings both share (-e, -n, -r, -i, --indent) mean the same in each.
var pythonYqFlags = []string{
	"-y", "-Y", "--arg", "--argjson", "--slurpfile", "--rawfile", "--args", "--jsonargs",
	"-S", "--tab", "-a", "-c", "-s", "-R", "--raw-output0", "--stream",
}

func (inv *invocation) pythonYq() bool { return pythonYqForm(inv.argv) }

// runPythonYq is python yq: the jq program over each file's YAML documents,
// printing jq's JSON unless -y asks for YAML. -i rewrites each file with
// its own output through the pinned write door.
func runPythonYq(inv *invocation) error {
	if !inv.flag("-i") {
		return runJqLanguage(inv, jqDialect{yamlInput: true, pythonYAML: true})
	}
	args, err := inv.jqArguments()
	if err != nil || args == nil {
		return inv.reportUsage(err)
	}
	for _, file := range args.files {
		if err := inv.reportUsage(inv.rewritePythonYq(args, file)); err != nil || inv.status != 0 {
			return err
		}
	}
	return nil
}

// rewritePythonYq runs the program over one file and publishes its results.
func (inv *invocation) rewritePythonYq(args *jqArgs, file commandprogram.Field) error {
	if file.Value == "-" {
		return inv.usage(file.Value, "a FILE for -i")
	}
	bound, err := inv.paths.Bind(inv.ctx, file.Value, true)
	if err != nil {
		return err
	}
	source, err := inv.captureSource(file)
	if err != nil {
		return err
	}
	destination, err := inv.owners.Revisions.CaptureDestination(inv.ctx, inv.tc, bound.Resolved.Abs)
	if err != nil {
		return err
	}
	if err := inv.recordPin(destination); err != nil {
		return err
	}
	edited, err := inv.pythonYqResult(args, file, cmp.Or(bound.Resolved.DisplayPath, file.Value), source)
	if err != nil || inv.status != 0 || edited == source.text {
		return err
	}
	return inv.publishEdited(source, destination, edited)
}

// pythonYqResult is the file's new text, or none when the program's status
// refuses it. The documents change where the results differ. Results that ask
// for another layout, or that come from joined or taken apart documents, are
// printed as they are without -i, when the print loses nothing.
func (inv *invocation) pythonYqResult(args *jqArgs, file commandprogram.Field, displayPath string, source *source) (string, error) {
	layout, err := inv.layout()
	if err != nil {
		return "", err
	}
	doc, err := inv.openDocument(displayPath, "", source.text)
	if err != nil {
		return "", err
	}
	if err := inv.refuseOtherOutput(layout, doc.Format()); err != nil {
		return "", err
	}
	// The layout options are of JSON; YAML output only takes their key order,
	// which its results already have.
	inPlace := layout.plain() || layout.yaml
	if inv.flag("-s") || inv.flag("--stream") || layout.yaml && doc.Format() != "yaml" {
		inPlace = false
	}
	if !inPlace {
		if err := doc.PlainPrintable(); err != nil {
			return "", err
		}
	}
	edit := &jqEdit{}
	if edit.documents, err = doc.Inputs(); err != nil {
		return "", err
	}
	printed, err := inv.owners.Revisions.NewBufferedBytes(inv.ctx, inv.owners.limit("whole_file_bytes"), "whole_file_bytes")
	if err != nil {
		return "", err
	}
	defer printed.Close()
	stdout := inv.out
	defer func() { inv.out = stdout }()
	inv.out = &output{ctx: inv.ctx, w: printed, maximum: inv.owners.limit("whole_file_bytes"), limitID: "whole_file_bytes"}
	if err := runJqLanguage(inv, jqDialect{yamlInput: true, pythonYAML: true, files: commandprogram.Fields{file}, captured: source, edit: edit}); err != nil || inv.status != 0 {
		return "", err
	}
	if inPlace {
		return doc.Apply(args.query, edit.documents, edit.results)
	}
	if err := doc.Admit(args.query, edit.results); err != nil {
		return "", err
	}
	return string(printed.Bytes), nil
}

// refuseOtherOutput refuses an option whose output would leave the file in
// another format than its own. -y asks for YAML by name.
func (inv *invocation) refuseOtherOutput(layout outputLayout, format string) error {
	for _, item := range inv.argv.Items {
		if item.Option == nil {
			continue
		}
		key := item.Option.Key
		foreign := false
		switch key {
		case "-R":
			return inv.usage(key, "no -R: -i edits the documents of a file, and -R reads its lines")
		case "-s", "--stream":
			foreign = format != "json"
		case "-S", "-c", "--tab", "-a", "-I":
			foreign = format != "json" && !layout.plain()
		case "-j", "--raw-output0":
			foreign = true
		}
		switch {
		case !foreign || layout.yaml:
		case format == "yaml":
			return inv.usage(key, "-y beside "+key+": -i keeps a YAML file in YAML, and without -y the output is JSON")
		default:
			return inv.usage(key, "no "+key+": -i keeps the file in "+strings.ToUpper(format)+", and this output is not")
		}
	}
	return nil
}
