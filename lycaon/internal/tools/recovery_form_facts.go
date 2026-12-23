package tools

import (
	"context"

	"github.com/lycaon/lycaon/internal/hostsyntax"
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
	admittedCalls := func(invocations ...[]string) []hostsyntax.Shell {
		if !cmdFieldAdmitted {
			return []hostsyntax.Shell{}
		}
		out := make([]hostsyntax.Shell, 0, len(invocations))
		for _, words := range invocations {
			if len(words) > 0 && request.ProgramInvocation(ctx, words...) {
				out = append(out, hostsyntax.ShellCommand(words...))
			}
		}
		return out
	}
	admittedCall := func(words ...string) hostsyntax.Value {
		if !cmdFieldAdmitted || len(words) == 0 || !request.ProgramInvocation(ctx, words...) {
			return nil
		}
		return hostsyntax.ShellCommand(words...)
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

	oar.RegisterRecoveryCall(gc, oar.KeyCommandLoaderCall, func(*oar.GuardContext) hostsyntax.Value {
		if !cmdLoadable {
			return nil
		}
		return toolreach.Load(toolreach.ProgramTool).Text()
	})
	oar.RegisterRecoveryCall(gc, oar.KeyUncompressedReaderCall, func(*oar.GuardContext) hostsyntax.Value {
		if request.Status("read") == toolreach.Callable && request.AcceptsField("read", "path") {
			return (toolreach.Call{Tool: "read", Partial: true}).Text()
		}
		return nil
	})

	registerReadFormRecoveryFacts(gc, admittedIDs, admittedCalls, loaderOnly)
	registerWriteAndArchiveFormRecoveryFacts(gc, admittedIDs, admittedCalls, admittedCall, loaderOnly, cmdFieldAdmitted, cmdLoaderOnly, request)
	registerSingleProgramReachFacts(ctx, gc, cmdCallable, cmdFieldAdmitted, request)
}

func registerWriteAndArchiveFormRecoveryFacts(
	gc *oar.GuardContext,
	admittedIDs func(...[]string) []string,
	admittedCalls func(...[]string) []hostsyntax.Shell,
	admittedCall func(...string) hostsyntax.Value,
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
	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedArchiveForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(unzipStream, tarList, tarExtract) })
	oar.RegisterRecoveryCall(gc, oar.KeyArchiveUnzipStreamCall, func(*oar.GuardContext) hostsyntax.Value { return admittedCall(unzipStream...) })
	oar.RegisterRecoveryCall(gc, oar.KeyArchiveTarListCall, func(*oar.GuardContext) hostsyntax.Value { return admittedCall(tarList...) })
	oar.RegisterRecoveryCall(gc, oar.KeyArchiveTarExtractCall, func(*oar.GuardContext) hostsyntax.Value { return admittedCall(tarExtract...) })
	oar.RegisterRecoveryProvider(gc, oar.KeyArchiveFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(unzipStream, tarList, tarExtract) })

	patchMut := []string{"patch", "-p1", "-i", "PATCH"}
	sedMut := []string{"sed", "-i", "s/OLD/NEW/", "FILE"}
	teeMut := []string{"tee", "FILE"}
	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedMutationForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(patchMut, sedMut, teeMut) })
	oar.RegisterRecoveryProvider(gc, oar.KeyMutationFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(patchMut, sedMut, teeMut) })

	sedSecret := []string{"sed", "-i", "s/OLD/KEY=<reference>/", "FILE"}
	yqSecret := []string{"yq", "-i", ".key = \"<reference>\"", "FILE"}
	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedSecretConfigForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(sedSecret) })
	oar.RegisterRecoveryCall(gc, oar.KeySecretJqEditCall, func(*oar.GuardContext) hostsyntax.Value { return admittedCall(yqSecret...) })
	oar.RegisterRecoveryProvider(gc, oar.KeySecretExternalCommandAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted && request.ProgramMode("external", "dispatch")
	})
	oar.RegisterRecoveryProvider(gc, oar.KeySecretVariableAdmitted, func(*oar.GuardContext) bool {
		return cmdFieldAdmitted || request.Status("verify") == toolreach.Callable
	})
	oar.RegisterRecoveryProvider(gc, oar.KeySecretFormsLoadableWithoutSchema, func(*oar.GuardContext) bool {
		return loaderOnly(sedSecret, yqSecret) || (cmdLoaderOnly && request.ProgramMode("external", "dispatch"))
	})
}

func registerReadFormRecoveryFacts(
	gc *oar.GuardContext,
	admittedIDs func(...[]string) []string,
	admittedCalls func(...[]string) []hostsyntax.Shell,
	loaderOnly func(...[]string) bool,
) {
	sedLines := []string{"sed", "-n", "1,10p", "FILE"}
	catLines := []string{"cat", "-n", "FILE"}
	catFile := []string{"cat", "FILE"}
	headFile := []string{"head", "FILE"}
	tailFile := []string{"tail", "FILE"}
	grepPlain := []string{"grep", "PATTERN", "FILE"}

	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedRangeReadForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(sedLines, catLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyRangeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(sedLines, catLines) })

	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedFileReadForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(catFile, headFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyFileReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, headFile, sedLines) })

	oar.RegisterRecoveryCalls(gc, oar.KeyAdmittedRawReadForms, func(*oar.GuardContext) []hostsyntax.Shell { return admittedCalls(catFile, sedLines) })
	oar.RegisterRecoveryProvider(gc, oar.KeyRawReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(catFile, sedLines) })

	oar.RegisterRecoveryProvider(gc, oar.KeyAdmittedLargeReadForms, func(*oar.GuardContext) []string { return admittedIDs(headFile, tailFile, sedLines, grepPlain) })
	oar.RegisterRecoveryProvider(gc, oar.KeyLargeReadFormsLoadableWithoutSchema, func(*oar.GuardContext) bool { return loaderOnly(headFile, tailFile, sedLines, grepPlain) })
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
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "yq", "-i", ".", "FILE")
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
}
