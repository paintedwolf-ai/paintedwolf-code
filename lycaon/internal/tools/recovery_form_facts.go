package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func registerCommandFormRecoveryFacts(ctx context.Context, gc *oar.GuardContext, request toolreach.Request) {
	cmdStatus := request.Status(toolreach.ProgramTool)
	cmdCallable := cmdStatus == toolreach.Callable
	cmdLoadable := cmdStatus == toolreach.Loadable
	_, hasCmdSchema := request.ToolSchema(toolreach.ProgramTool)
	cmdFieldAdmitted := request.AcceptsField(toolreach.ProgramTool, "command")
	cmdLoaderOnly := cmdLoadable && !hasCmdSchema

	admittedIDs := func(invocations ...[]string) []string {
		if !cmdFieldAdmitted {
			return []string{}
		}
		out := make([]string, 0, len(invocations))
		for _, words := range invocations {
			if len(words) > 0 && request.ProgramInvocation(ctx, words...) {
				out = append(out, words[0])
			}
		}
		return out
	}
	admittedCalls := func(invocations ...[]string) []string {
		if !cmdFieldAdmitted {
			return []string{}
		}
		out := make([]string, 0, len(invocations))
		for _, words := range invocations {
			if len(words) > 0 && request.ProgramInvocation(ctx, words...) {
				out = append(out, toolreach.QuoteProgram(words))
			}
		}
		return out
	}
	admittedCall := func(words ...string) string {
		if !cmdFieldAdmitted || len(words) == 0 || !request.ProgramInvocation(ctx, words...) {
			return ""
		}
		return toolreach.QuoteProgram(words)
	}
	loaderOnly := func(invocations ...[]string) bool {
		if !cmdLoaderOnly {
			return false
		}
		for _, words := range invocations {
			if len(words) > 0 && request.ProgramInvocation(ctx, words...) {
				return true
			}
		}
		return false
	}

	oar.RegisterRecoveryProvider(gc, oar.FactCommandLoaderCall, func(*oar.GuardContext) string {
		if !cmdLoadable {
			return ""
		}
		return toolreach.Load(toolreach.ProgramTool).Text()
	})
	oar.RegisterRecoveryProvider(gc, oar.FactUncompressedReaderCall, func(*oar.GuardContext) string {
		if request.Status("read") == toolreach.Callable && request.AcceptsField("read", "path") {
			return (toolreach.Call{Tool: "read", Partial: true}).Text()
		}
		return ""
	})
	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedProcessCapabilityFields, func(*oar.GuardContext) []string {
		if !request.Known() || !cmdFieldAdmitted || !request.ProgramMode("external", "dispatch") {
			return []string{}
		}
		out := make([]string, 0, 2)
		for _, field := range []string{"capability_request.process_control", "capability_request.host_execution"} {
			if request.AcceptsField(toolreach.ProgramTool, field) {
				out = append(out, field)
			}
		}
		return out
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandLoadableWithoutSchema, func(*oar.GuardContext) bool {
		return request.Known() && cmdLoaderOnly && request.ProgramMode("external", "dispatch")
	})

	registerReadFormRecoveryFacts(put, admittedIDs, admittedCalls, admittedCall, loaderOnly)
	registerWriteAndArchiveFormRecoveryFacts(put, admittedIDs, admittedCalls, admittedCall, loaderOnly, cmdFieldAdmitted, cmdLoaderOnly, request)
	registerSingleProgramReachFacts(ctx, put, cmdCallable, cmdFieldAdmitted, request)
}

func registerWriteAndArchiveFormRecoveryFacts(
	put func(string, func() any),
	admittedIDs func(...[]string) []string,
	admittedCalls func(...[]string) []string,
	admittedCall func(...string) string,
	loaderOnly func(...[]string) bool,
	cmdFieldAdmitted bool,
	cmdLoaderOnly bool,
	request toolreach.Request,
) {
	sedEdit := []string{"sed", "s/a/b/", "FILE"}
	awkPrint := []string{"awk", "{print}", "FILE"}
	jqIdentity := []string{"jq", ".", "FILE"}
	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedStreamEditForms, func(*oar.GuardContext) []string { return admittedIDs(sedEdit, awkPrint, jqIdentity) })
	oar.RegisterRecoveryProvider(gc, oar.FactStreamEditFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedEdit, awkPrint, jqIdentity) })

	unzipStream := []string{"unzip", "-p", "ARCHIVE.zip", "MEMBER"}
	tarList := []string{"tar", "-t", "-f", "ARCHIVE.tar"}
	tarExtract := []string{"tar", "-x", "-f", "ARCHIVE.tar"}
	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedArchiveForms, func(*oar.GuardContext) []string { return admittedCalls(unzipStream, tarList, tarExtract) })
	oar.RegisterRecoveryProvider(gc, oar.FactArchiveUnzipStreamCall, func(*oar.GuardContext) string { return admittedCall(unzipStream...) })
	oar.RegisterRecoveryProvider(gc, oar.FactArchiveTarListCall, func(*oar.GuardContext) string { return admittedCall(tarList...) })
	oar.RegisterRecoveryProvider(gc, oar.FactArchiveTarExtractCall, func(*oar.GuardContext) string { return admittedCall(tarExtract...) })
	oar.RegisterRecoveryProvider(gc, oar.FactArchiveFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(unzipStream, tarList, tarExtract) })

	editMut := []string{"edit", "--path", "FILE", "--old-string", "OLD", "--new-string", "NEW"}
	replaceMut := []string{"replace-lines", "--path", "FILE", "--start", "1", "--end", "1", "--content", "NEW"}
	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedMutationForms, func(*oar.GuardContext) []string { return admittedCalls(editMut, replaceMut) })
	oar.RegisterRecoveryProvider(gc, oar.FactMutationFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(editMut, replaceMut) })

	editSecret := []string{"edit", "--path", "FILE", "--old-string", "OLD", "--new-string", "KEY=<reference>"}
	replaceSecret := []string{"replace-lines", "--path", "FILE", "--start", "1", "--end", "1", "--content", "KEY=<reference>"}
	jqSecret := []string{"jq-edit", "--path", "FILE", "--query", ".key = $value", "--arg", "value", "<reference>"}
	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedSecretConfigForms, func(*oar.GuardContext) []string { return admittedCalls(editSecret, replaceSecret) })
	oar.RegisterRecoveryProvider(gc, oar.FactSecretJqEditCall, func(*oar.GuardContext) string { return admittedCall(jqSecret...) })
	oar.RegisterRecoveryProvider(gc, oar.FactSecretExternalCommandAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramMode("external", "dispatch")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactSecretVariableAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted || request.Status("verify") == toolreach.Callable
	})
	oar.RegisterRecoveryProvider(gc, oar.FactSecretFormsLoadableWithoutSchema, func(*oar.GuardContext) bool {
		return loaderOnly(editSecret, replaceSecret, jqSecret) || (cmdLoaderOnly && request.ProgramMode("external", "dispatch"))
	})
}

func registerReadFormRecoveryFacts(
	put func(string, func() any),
	admittedIDs func(...[]string) []string,
	admittedCalls func(...[]string) []string,
	admittedCall func(...string) string,
	loaderOnly func(...[]string) bool,
) {
	sedLines := []string{"sed", "-n", "1,10p", "FILE"}
	catLines := []string{"cat", "-n", "FILE"}
	catFile := []string{"cat", "FILE"}
	headFile := []string{"head", "FILE"}
	tailFile := []string{"tail", "FILE"}
	grepLines := []string{"grep", "-n", "PATTERN", "FILE"}
	rgLines := []string{"rg", "-n", "PATTERN", "FILE"}
	grepPlain := []string{"grep", "PATTERN", "FILE"}
	rgSymbol := []string{"rg", "-n", "SYMBOL", "FILE"}

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedSourceReadForms, func(*oar.GuardContext) []string { return admittedCalls(sedLines, catLines) })
	oar.RegisterRecoveryProvider(gc, oar.FactSourceReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedLines, catLines) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedRangeReadForms, func(*oar.GuardContext) []string { return admittedCalls(sedLines, catLines) })
	oar.RegisterRecoveryProvider(gc, oar.FactRangeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedLines, catLines) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedTextSearchForms, func(*oar.GuardContext) []string { return admittedCalls(grepLines, rgLines) })
	oar.RegisterRecoveryProvider(gc, oar.FactTextSearchFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(grepLines, rgLines) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedFileReadForms, func(*oar.GuardContext) []string { return admittedCalls(catFile, headFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.FactFileReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, headFile, sedLines) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedRawReadForms, func(*oar.GuardContext) []string { return admittedCalls(catFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.FactRawReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, sedLines) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedLargeReadForms, func(*oar.GuardContext) []string { return admittedIDs(headFile, tailFile, sedLines, grepPlain) })
	oar.RegisterRecoveryProvider(gc, oar.FactLargeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(headFile, tailFile, sedLines, grepPlain) })

	oar.RegisterRecoveryProvider(gc, oar.FactAdmittedReadAddressingForms, func(*oar.GuardContext) []string { return admittedCalls(rgSymbol, sedLines, headFile, tailFile) })
	oar.RegisterRecoveryProvider(gc, oar.FactReadSymbolCall, func(*oar.GuardContext) string { return admittedCall(rgSymbol...) })
	oar.RegisterRecoveryProvider(gc, oar.FactReadRangeCall, func(*oar.GuardContext) string { return admittedCall(sedLines...) })
	oar.RegisterRecoveryProvider(gc, oar.FactReadWindowCalls, func(*oar.GuardContext) []string { return admittedCalls(headFile, tailFile) })
	oar.RegisterRecoveryProvider(gc, oar.FactReadAddressingFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(rgSymbol, sedLines, headFile, tailFile) })
}

func registerSingleProgramReachFacts(
	ctx context.Context,
	put func(string, func() any),
	cmdCallable bool,
	cmdFieldAdmitted bool,
	request toolreach.Request,
) {
	callableAdmitted := cmdCallable && cmdFieldAdmitted
	oar.RegisterRecoveryProvider(gc, oar.FactCommandJqEditReachable, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "jq-edit", "--path", "FILE", "--query", ".")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandGitConfigReachable, func(*oar.GuardContext) bool {
		return callableAdmitted &&
			request.ProgramInvocation(ctx, "git", "config", "--list") &&
			request.ProgramInvocation(ctx, "git", "config", "--get", "core.bare")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandWcReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "wc", "-l", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandTeeReachable, func(*oar.GuardContext) bool { return callableAdmitted && request.ProgramInvocation(ctx, "tee", "FILE") })
	oar.RegisterRecoveryProvider(gc, oar.FactCommandSedReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "sed", "-n", "1,10p", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandFindReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "find", ".", "-type", "f")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandGrepReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "grep", "-n", "PATTERN", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.FactCommandRepoMapReachable, func(*oar.GuardContext) bool { return callableAdmitted && request.ProgramInvocation(ctx, "repo-map") })
}
