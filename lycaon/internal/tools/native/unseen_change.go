package native

import (
	"context"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// taking says how an operation takes the content of a file away.
type taking struct {
	removes bool
	// savesDrafts is set when unsaved text is saved after this check, so that it
	// goes too. Otherwise it is in the file already or stays in its open document.
	savesDrafts bool
}

// checkTaken checks the files that a command is about to remove or to write
// over. A folder stands for the files in it that the session knows.
func checkTaken(ctx context.Context, tctx tools.ToolContext, memory *toolcontract.ProgramMemory, take taking, target mutationTarget) ([]sourceview.UnseenChange, error) {
	if tctx.Source.History.Reads == nil {
		return nil, nil
	}
	files, release, err := takenFiles(ctx, tctx, memory, take, target)
	defer release()
	if err != nil {
		return nil, err
	}
	return sourceview.CheckReplaced(ctx, tctx, files...)
}

// takenFiles returns the content that goes with target, held until release.
func takenFiles(ctx context.Context, tctx tools.ToolContext, memory *toolcontract.ProgramMemory, take taking, target mutationTarget) (files []sourceview.Replaced, release func(), err error) {
	var held []func()
	release = func() {
		for _, done := range held {
			done()
		}
	}
	targets := []mutationTarget{target}
	if info, err := os.Lstat(target.Abs); err == nil && info.IsDir() {
		targets = nil
		for _, abs := range sourceview.KnownFilesUnder(ctx, tctx, target.Abs) {
			rel, err := filepath.Rel(target.Abs, abs)
			if err != nil {
				return nil, release, err
			}
			targets = append(targets, mutationTarget{Abs: abs, Location: fseffect.Location{Root: target.Location.Root, Rel: filepath.Join(target.Location.Rel, rel)}})
		}
	}
	for _, target := range targets {
		if take.savesDrafts {
			draft, err := sourceview.UnsavedDocument(ctx, tctx, target.Abs)
			if err != nil {
				return nil, release, err
			}
			if draft != nil {
				files = append(files, sourceview.Replaced{Abs: target.Abs, Removes: take.removes, SHA256: draft.BaseSHA256, Document: draft})
				continue
			}
		}
		info, err := os.Lstat(target.Abs)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := captureAgentFileAt(target.Location, ctx, memory, true)
		if file.release != nil {
			held = append(held, file.release)
		}
		if err != nil {
			return nil, release, err
		}
		if file.exists {
			files = append(files, sourceview.Replaced{Abs: target.Abs, Removes: take.removes, SHA256: file.sha256, Content: file.content})
		}
	}
	return files, release, nil
}

// captureReplacement records the text that a copy or a move put in the place of
// another. A file that stood there alone is no edit.
func captureReplacement(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved, before syntaxhealth.Before, memory *toolcontract.ProgramMemory) {
	if !before.Exists || before.Unknown {
		return
	}
	now := textBeforeMove(ctx, resolvedMutationTarget(resolved), memory)
	if now.Exists && !now.Unknown {
		captureFileEdit(tctx, resolved, textEdit{before: &before.Text, after: now.Text})
	}
}
