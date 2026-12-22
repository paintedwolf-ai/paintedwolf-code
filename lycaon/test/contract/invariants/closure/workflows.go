package closure

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib"
)

const (
	packs        = "lycaon/config/packs/painted-wolf"
	bugbashFile  = packs + "/bugbash/workflows/bugbash/workflow.yaml"
	registryFile = packs + "/platform/workflows/registry.yaml"
)

func launchWorkflowsAreInTheProductCatalog(r *invariants.Run) {
	doc := invariants.YAML(r, bugbashFile)
	const key = "bugbash@1.1.0"
	for _, field := range []struct{ name, want string }{
		{"id", "bugbash"}, {"version", "1.1.0"}, {"trigger", "/bugbash"}, {"topology", "bugbash"},
	} {
		n := doc.Child(r, field.name).Node
		if n.Value != field.want {
			r.ReportInput(snib.InputSite{File: doc.File, Line: n.Line, Key: key}, "%s is %q, want %q", field.name, n.Value, field.want)
		}
	}
}

func ambientAttachIsABijection(r *invariants.Run) {
	ref := invariants.YAML(r, registryFile).Child(r, "default_ambient_workflow")
	id := ref.Child(r, "id").Node
	key := id.Value + "@" + ref.Child(r, "version").Node.Value
	var attached []snib.Item
	for _, file := range invariants.WorkflowFiles(r) {
		doc := invariants.YAML(r, file)
		var raw struct {
			Attach struct {
				Policy string `yaml:"policy"`
			} `yaml:"attach"`
		}
		r.Must(doc.Node.Decode(&raw))
		if raw.Attach.Policy != "session_create" {
			continue
		}
		name := doc.Child(r, "id").Node.Value + "@" + doc.Child(r, "version").Node.Value
		site := snib.InputSite{File: file, Line: doc.Child(r, "attach", "policy").Node.Line, Key: name}
		if name != "implement@1.0.0" {
			r.ReportInput(site, "only implement@1.0.0 attaches at session creation")
		}
		attached = append(attached, snib.InputItem(site))
	}
	r.Agree(snib.Side{Name: "ambient workflow registry", Items: []snib.Item{snib.InputItem(snib.InputSite{File: ref.File, Line: id.Line, Key: key})}},
		snib.Side{Name: "session creation attachments", Items: attached, AllowEmptyReason: "an absent attachment is reported at the registry entry"})
}
