package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// The statuses a shell gives a command that did not start: one that it did not
// find, and one that it found and could not run.
const (
	statusNotFound    = 127
	statusNotRunnable = 126
)

// shellStartFailure reads how Bash reports that program did not start: its
// status, and the word or path it tried with the reason. It reports false when
// the host, not the program, is why nothing started.
func shellStartFailure(err error, program, cwd string) (status int, reason string, ok bool) {
	if errors.Is(err, osexec.ErrNotFound) || confine.IsCommandNotFound(err) {
		return statusNotFound, program + ": command not found", true
	}
	path, errno, refused := confine.StartRefusal(err)
	if !refused {
		// The arguments also pass through the host's own helper.
		if !errors.Is(err, syscall.E2BIG) {
			return 0, "", false
		}
		errno = syscall.E2BIG
	}
	if path == "" || strings.ContainsRune(program, '/') {
		path = program
	}
	status, text := statusNotRunnable, projectpaths.UtilityMessage(errno)
	if errors.Is(errno, syscall.ENOENT) {
		status = statusNotFound
	}
	file := path
	if !filepath.IsAbs(file) {
		file = filepath.Join(cwd, file)
	}
	if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
		if interpreter := unusableInterpreter(file); interpreter != "" {
			return statusNotRunnable, path + ": " + interpreter + ": bad interpreter: " + text, true
		}
		if status == statusNotFound {
			// The file is there, but not the loader that it needs.
			text = "cannot execute: required file not found"
		}
	}
	return status, path + ": " + text, true
}

// unusableInterpreter is the interpreter on the first line of a script, if the
// system cannot run it.
func unusableInterpreter(script string) string {
	file, err := os.Open(script)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	start, err := io.ReadAll(io.LimitReader(file, 256))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(start), "\n")
	named, isScript := strings.CutPrefix(line, "#!")
	words := strings.Fields(named)
	if !isScript || len(words) == 0 {
		return ""
	}
	if info, err := os.Stat(words[0]); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return ""
	}
	return words[0]
}

// notStarted settles a command that did not start as a shell does: the reason on
// stderr and an ordinary status, after which the script goes on.
func notStarted(stderr io.Writer, status int, reason string) toolcontract.ProducerResult {
	_, _ = fmt.Fprintf(stderr, "bash: %s\n", reason)
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}
}

// runEmptyWord settles a command whose word is empty after expansion. There is
// no program to review or start, so only its redirections take place.
func (d *ProgramDispatcher) runEmptyWord(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (commandprogram.CallOutcome, error) {
	d.noteNotStarted(request)
	request.OperationID, request.Argv = ":", commandprogram.Fields{{Value: ":", Span: request.Argv[0].Span}}
	return d.InvokeEvaluator(ctx, request, streams, func(_ context.Context, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		return notStarted(nonNilWriter(streams.Error), statusNotFound, ": command not found"), nil
	})
}

// noteNotStarted keeps the variables without a value in the word that named a
// program which did not start, for the program's result.
func (d *ProgramDispatcher) noteNotStarted(request commandprogram.OperationRequest) {
	words := externalFields(request.Argv)
	if len(words) == 0 || len(words[0].UnsetExpansions()) == 0 {
		return
	}
	word := words[0]
	unstarted := tools.UnstartedProgram{Program: request.Marks.Shown(word.Value), Line: request.Invocation.Span.Line}
	for _, unset := range word.UnsetExpansions() {
		unstarted.Unset = append(unstarted.Unset, unset.Name)
	}
	d.run.tc.Effects.Out.AddUnstartedProgram(unstarted)
}
