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

	put := func(bare string, compute func() any) {
		gc.RegisterProvider("paintedwolf."+bare, func(target *oar.GuardContext) error {
			if target.ObservationData == nil {
				target.ObservationData = map[string]any{}
			}
			target.ObservationData[bare] = compute()
			return nil
		})
	}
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

	put("command_loader_call", func() any {
		if !cmdLoadable {
			return nil
		}
		return toolreach.Load(toolreach.ProgramTool).Text()
	})
	put("uncompressed_reader_call", func() any {
		if request.Status("read") == toolreach.Callable && request.AcceptsField("read", "path") {
			return (toolreach.Call{Tool: "read", Partial: true}).Text()
		}
		return nil
	})

	registerReadFormRecoveryFacts(put, admittedIDs, admittedCalls, loaderOnly)
	registerWriteAndArchiveFormRecoveryFacts(put, admittedIDs, admittedCalls, admittedCall, loaderOnly, cmdFieldAdmitted, cmdLoaderOnly, request)
	registerSingleProgramReachFacts(ctx, put, cmdCallable, cmdFieldAdmitted, request)
}

func registerWriteAndArchiveFormRecoveryFacts(
	put func(string, func() any),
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
	put("admitted_stream_edit_forms", func() any { return admittedIDs(sedEdit, awkPrint, jqIdentity) })
	put("stream_edit_forms_loadable_without_schema", func() any { return loaderOnly(sedEdit, awkPrint, jqIdentity) })

	unzipStream := []string{"unzip", "-p", "ARCHIVE.zip", "MEMBER"}
	tarList := []string{"tar", "-t", "-f", "ARCHIVE.tar"}
	tarExtract := []string{"tar", "-x", "-f", "ARCHIVE.tar"}
	put("admitted_archive_forms", func() any { return admittedCalls(unzipStream, tarList, tarExtract) })
	put("archive_unzip_stream_call", func() any { return admittedCall(unzipStream...) })
	put("archive_tar_list_call", func() any { return admittedCall(tarList...) })
	put("archive_tar_extract_call", func() any { return admittedCall(tarExtract...) })
	put("archive_forms_loadable_without_schema", func() any { return loaderOnly(unzipStream, tarList, tarExtract) })

	patchMut := []string{"patch", "-p1", "-i", "PATCH"}
	sedMut := []string{"sed", "-i", "s/OLD/NEW/", "FILE"}
	teeMut := []string{"tee", "FILE"}
	put("admitted_mutation_forms", func() any { return admittedCalls(patchMut, sedMut, teeMut) })
	put("mutation_forms_loadable_without_schema", func() any { return loaderOnly(patchMut, sedMut, teeMut) })

	sedSecret := []string{"sed", "-i", "s/OLD/KEY=<reference>/", "FILE"}
	yqSecret := []string{"yq", "-i", ".key = \"<reference>\"", "FILE"}
	put("admitted_secret_config_forms", func() any { return admittedCalls(sedSecret) })
	put("secret_jq_edit_call", func() any { return admittedCall(yqSecret...) })
	put("secret_external_command_admitted", func() any {
		return cmdFieldAdmitted && request.ProgramMode("external", "dispatch")
	})
	put("secret_variable_admitted", func() any {
		return cmdFieldAdmitted || request.Status("verify") == toolreach.Callable
	})
	put("secret_forms_loadable_without_schema", func() any {
		return loaderOnly(sedSecret, yqSecret) || (cmdLoaderOnly && request.ProgramMode("external", "dispatch"))
	})
}

func registerReadFormRecoveryFacts(
	put func(string, func() any),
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

	put("admitted_range_read_forms", func() any { return admittedCalls(sedLines, catLines) })
	put("range_read_forms_loadable_without_schema", func() any { return loaderOnly(sedLines, catLines) })

	put("admitted_file_read_forms", func() any { return admittedCalls(catFile, headFile, sedLines) })
	put("file_read_forms_loadable_without_schema", func() any { return loaderOnly(catFile, headFile, sedLines) })

	put("admitted_raw_read_forms", func() any { return admittedCalls(catFile, sedLines) })
	put("raw_read_forms_loadable_without_schema", func() any { return loaderOnly(catFile, sedLines) })

	put("admitted_large_read_forms", func() any { return admittedIDs(headFile, tailFile, sedLines, grepPlain) })
	put("large_read_forms_loadable_without_schema", func() any { return loaderOnly(headFile, tailFile, sedLines, grepPlain) })
}

func registerSingleProgramReachFacts(
	ctx context.Context,
	put func(string, func() any),
	cmdCallable bool,
	cmdFieldAdmitted bool,
	request toolreach.Request,
) {
	callableAdmitted := cmdCallable && cmdFieldAdmitted
	put("command_jq_edit_reachable", func() any {
		return cmdFieldAdmitted && request.ProgramInvocation(ctx, "yq", "-i", ".", "FILE")
	})
	put("command_git_config_reachable", func() any {
		return callableAdmitted &&
			request.ProgramInvocation(ctx, "git", "config", "--list") &&
			request.ProgramInvocation(ctx, "git", "config", "--get", "core.bare")
	})
	put("command_wc_reachable", func() any { return callableAdmitted && request.ProgramInvocation(ctx, "wc", "-l", "FILE") })
	put("command_tee_reachable", func() any { return callableAdmitted && request.ProgramInvocation(ctx, "tee", "FILE") })
	put("command_sed_reachable", func() any {
		return callableAdmitted && request.ProgramInvocation(ctx, "sed", "-n", "1,10p", "FILE")
	})
}
