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

	oar.RegisterRecoveryProvider(gc, oar.KeyCommandLoaderCall, func(*oar.GuardContext) string {
		if !cmdLoadable {
			return ""
		}
		return toolreach.Load(toolreach.ProgramTool).Text()
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyUncompressedReaderCall, func(*oar.GuardContext) string {
		if request.Status("read") == toolreach.Callable && request.AcceptsField("read", "path") {
			return (toolreach.Call{Tool: "read", Partial: true}).Text()
		}
		return ""
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedProcessCapabilityFields, func(*oar.GuardContext) []string {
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
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandLoadableWithoutSchema, func(*oar.GuardContext) bool {
		return request.Known() && cmdLoaderOnly && request.ProgramMode("external", "dispatch")
	})

	registerReadFormRecoveryFacts(gc, admittedIDs, admittedCalls, admittedCall, loaderOnly)
	registerWriteAndArchiveFormRecoveryFacts(gc, admittedIDs, admittedCalls, admittedCall, loaderOnly, cmdFieldAdmitted, cmdLoaderOnly, request)
	registerSingleProgramReachFacts(ctx, gc, cmdCallable, cmdFieldAdmitted, request)
}

func registerWriteAndArchiveFormRecoveryFacts(
	gc *oar.GuardContext,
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
	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedStreamEditForms, func(*oar.GuardContext) []string { return admittedIDs(sedEdit, awkPrint, jqIdentity) })
	oar.RegisterRecoveryProvider(gc, oar.KeyStreamEditFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedEdit, awkPrint, jqIdentity) })

	unzipStream := []string{"unzip", "-p", "ARCHIVE.zip", "MEMBER"}
	tarList := []string{"tar", "-t", "-f", "ARCHIVE.tar"}
	tarExtract := []string{"tar", "-x", "-f", "ARCHIVE.tar"}
	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedArchiveForms, func(*oar.GuardContext) []string { return admittedCalls(unzipStream, tarList, tarExtract) })
	oar.RegisterRecoveryProvider(gc, oar.KeyArchiveUnzipStreamCall, func(*oar.GuardContext) string { return admittedCall(unzipStream...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyArchiveTarListCall, func(*oar.GuardContext) string { return admittedCall(tarList...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyArchiveTarExtractCall, func(*oar.GuardContext) string { return admittedCall(tarExtract...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyArchiveFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(unzipStream, tarList, tarExtract) })

	editMut := []string{"edit", "--path", "FILE", "--old-string", "OLD", "--new-string", "NEW"}
	replaceMut := []string{"replace-lines", "--path", "FILE", "--start", "1", "--end", "1", "--content", "NEW"}
	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedMutationForms, func(*oar.GuardContext) []string { return admittedCalls(editMut, replaceMut) })
	oar.RegisterRecoveryProvider(gc, oar.KeyMutationFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(editMut, replaceMut) })

	editSecret := []string{"edit", "--path", "FILE", "--old-string", "OLD", "--new-string", "KEY=<reference>"}
	replaceSecret := []string{"replace-lines", "--path", "FILE", "--start", "1", "--end", "1", "--content", "KEY=<reference>"}
	jqSecret := []string{"jq-edit", "--path", "FILE", "--query", ".key = $value", "--arg", "value", "<reference>"}
	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedSecretConfigForms, func(*oar.GuardContext) []string { return admittedCalls(editSecret, replaceSecret) })
	oar.RegisterRecoveryProvider(gc, oar.KeySecretJqEditCall, func(*oar.GuardContext) string { return admittedCall(jqSecret...) })
	oar.RegisterRecoveryProvider(gc, oar.KeySecretExternalCommandAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramMode("external", "dispatch")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeySecretVariableAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted
	})
	oar.RegisterRecoveryProvider(gc, oar.KeySecretFormsLoadableWithoutSchema, func(*oar.GuardContext) bool {
		return loaderOnly(editSecret, replaceSecret, jqSecret) || (cmdLoaderOnly && request.ProgramMode("external", "dispatch"))
	})
}

func registerReadFormRecoveryFacts(
	gc *oar.GuardContext,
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

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedSourceReadForms, func(*oar.GuardContext) []string { return admittedCalls(sedLines, catLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeySourceReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedLines, catLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedRangeReadForms, func(*oar.GuardContext) []string { return admittedCalls(sedLines, catLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyRangeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedLines, catLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedTextSearchForms, func(*oar.GuardContext) []string { return admittedCalls(grepLines, rgLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyTextSearchFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(grepLines, rgLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedFileReadForms, func(*oar.GuardContext) []string { return admittedCalls(catFile, headFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyFileReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, headFile, sedLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedRawReadForms, func(*oar.GuardContext) []string { return admittedCalls(catFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyRawReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, sedLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedLargeReadForms, func(*oar.GuardContext) []string { return admittedIDs(headFile, tailFile, sedLines, grepPlain) })
	oar.RegisterRecoveryProvider(gc, oar.KeyLargeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(headFile, tailFile, sedLines, grepPlain) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedReadAddressingForms, func(*oar.GuardContext) []string { return admittedCalls(rgSymbol, sedLines, headFile, tailFile) })
	oar.RegisterRecoveryProvider(gc, oar.KeyReadSymbolCall, func(*oar.GuardContext) string { return admittedCall(rgSymbol...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyReadRangeCall, func(*oar.GuardContext) string { return admittedCall(sedLines...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyReadWindowCalls, func(*oar.GuardContext) []string { return admittedCalls(headFile, tailFile) })
	oar.RegisterRecoveryProvider(gc, oar.KeyReadAddressingFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(rgSymbol, sedLines, headFile, tailFile) })
}

func registerSingleProgramReachFacts(
	ctx context.Context,
	gc *oar.GuardContext,
	cmdCallable bool,
	cmdFieldAdmitted bool,
	request toolreach.Request,
) {
	callableAdmitted := cmdCallable && cmdFieldAdmitted
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandJqEditReachable, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "jq-edit", "--path", "FILE", "--query", ".")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandYqEditReachable, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "yq", "-i", ".", "FILE")
	})
	// A redirect needs the authority that tee needs for the same file.
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandTextFileReachable, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "cat", "FILE") && request.ProgramInvocation(ctx, "tee", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandGitConfigReachable, func(*oar.GuardContext) bool {
		return callableAdmitted &&
			request.ProgramInvocation(ctx, "git", "config", "--list") &&
			request.ProgramInvocation(ctx, "git", "config", "--get", "core.bare")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandWcReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "wc", "-l", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandTeeReachable, func(*oar.GuardContext) bool { return callableAdmitted && request.ProgramInvocation(ctx, "tee", "FILE") })
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandSedReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "sed", "-n", "1,10p", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandFindReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "find", ".", "-type", "f")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandGrepReachable, func(*oar.GuardContext) bool {
		return callableAdmitted && request.ProgramInvocation(ctx, "grep", "-n", "PATTERN", "FILE")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeyCommandRepoMapReachable, func(*oar.GuardContext) bool { return callableAdmitted && request.ProgramInvocation(ctx, "repo-map") })
}
