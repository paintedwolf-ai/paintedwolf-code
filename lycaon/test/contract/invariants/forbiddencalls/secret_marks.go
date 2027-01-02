package forbiddencalls

import "github.com/lycaon/lycaon/test/contract/invariants"

const secretmatchPkg = "github.com/lycaon/lycaon/internal/secretmatch"

// secretMarks hold the one place where a command's secrets get their values.
// They see calls by name, not a pattern of a reference that is spelled anew.
var secretMarks = []invariants.Invariant{{
	Name:  "a-command-knows-a-secret-by-its-mark",
	Claim: "While a command is evaluated, a secret is known by the mark it was given and never by the look of a text; a file or a page can hold a text that looks like a reference.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/secretmatch", "ContainsReferenceToken"), invariants.Func("internal/secretmatch", "ReplaceReferenceTokens"),
		invariants.Func("internal/commandprogram", "HoldsSecretMark"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/secret_marks.go:SecretMarks.markWhere", Reason: "gives the references that the submitted command states their marks"},
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/secret_derive.go:SecretMarks.Shown", Reason: "names the sources of a mark that was made from others"},
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/secret_derive.go:SecretMarks.sources", Reason: "reads the sources of a mark that was made from others"},
		{Call: "check", Finding: "violation", Key: "internal/commandprogram/descriptor_scope.go:descriptorScope.prepare", Reason: "refuses a file name that holds a reference, whoever wrote it"},
	},
	Check: func(r *invariants.Run) {
		looks := []invariants.Identity{
			{Pkg: secretmatchPkg, Name: "ContainsReferenceToken"}, {Pkg: secretmatchPkg, Name: "ReplaceReferenceTokens"},
			{Pkg: secretmatchPkg, Name: "ReferenceTokenIndexes"}, {Pkg: secretmatchPkg, Name: "ReferenceIDs"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/commandprogram") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "a secret is looked for by the shape of a text; ask for its mark with HoldsSecretMark")
			}, looks...)
		}
	},
}, {
	Name:    "a-started-program-gets-its-secrets-at-one-place",
	Claim:   "Every program that a command starts goes through launchWithInput, which puts the secrets of its input and its files in after the approval.",
	Anchors: []invariants.Anchor{invariants.Func("internal/tools/native/command", "launchWithInput"), invariants.Decl("internal/tools/native/command", "ExternalStages")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/tools/native/command/program_secret_marks.go:launchWithInput", Reason: "the one place"},
	},
	Check: func(r *invariants.Run) {
		launch := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/tools/native/command", Recv: "ExternalStages", Name: "Launch"}
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: commandSite(f, ref.Pos)}, "starts a program past launchWithInput, so a secret in its input would stay a stand-in")
			}, launch)
		}
	},
}}
