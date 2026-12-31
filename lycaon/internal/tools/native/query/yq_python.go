package query

import (
	"cmp"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	nativejq "github.com/lycaon/lycaon/internal/tools/native/jq"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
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
// refuses it. Results that ask for no other layout change the documents where
// they differ; others are printed as they are without -i.
func (inv *invocation) pythonYqResult(args *jqArgs, file commandprogram.Field, displayPath string, source *source) (string, error) {
	layout, err := inv.layout()
	if err != nil {
		return "", err
	}
	format, err := nativejq.DetectFormat(displayPath, "")
	if err != nil {
		return "", err
	}
	otherFormat := layout.yaml && (format == "json" || format == "toml")
	otherInput := inv.flag("-s") || inv.flag("-R") || inv.flag("--stream")
	var doc *nativejq.Document
	edit := &jqEdit{}
	if inPlace := !otherFormat && !otherInput && layout.plain(); inPlace || layout.yaml && !otherFormat && !inv.flag("-R") {
		if doc, err = inv.openDocument(displayPath, "", source.text); err != nil {
			return "", err
		}
		if inPlace {
			edit.documents, err = doc.Inputs()
		} else {
			err, doc = doc.PlainPrintable(), nil
		}
		if err != nil {
			return "", err
		}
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
	if len(edit.results) == 0 {
		return "", safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": displayPath, "query": args.query})
	}
	if doc != nil {
		return doc.Apply(args.query, edit.documents, edit.results)
	}
	return string(printed.Bytes), nil
}
