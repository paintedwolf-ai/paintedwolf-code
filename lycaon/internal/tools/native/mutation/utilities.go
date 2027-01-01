package mutation

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/errornode"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/datetext"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// each runs op for every operand, reporting ordinary failures and continuing;
// a typed stop ends the utility with the effects already committed.
func (inv *invocation) each(operands []string, op func(string) (int, error)) error {
	for _, operand := range operands {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		n, err := op(operand)
		inv.effects += n
		if err == nil {
			continue
		}
		if reason, ok := ordinary(err); ok {
			inv.fail(operand, reason)
			continue
		}
		return err
	}
	return nil
}

// eachReviewed is each for an operation that changes every operand on its own.
// What a person has to answer about any of them is asked once, before the first.
func (inv *invocation) eachReviewed(operands []string, op func(*invocation, string) (int, error)) error {
	ctx, err := native.ReviewBatch(inv.ctx, inv.tc, operands, func(tc tools.ToolContext, operand string) error {
		_, err := op(inv.preparing(tc), operand)
		return stopping(err)
	})
	if err != nil {
		return err
	}
	inv.ctx = ctx
	return inv.each(operands, func(operand string) (int, error) { return op(inv, operand) })
}

// preparing is the invocation while its changes are prepared for one review:
// what it reports is said when the operation runs.
func (inv *invocation) preparing(tc tools.ToolContext) *invocation {
	preparing := *inv
	preparing.tc, preparing.stdout, preparing.stderr = tc, io.Discard, io.Discard
	return &preparing
}

// stopping is err unless it is a failure the utility reports and goes on from.
func stopping(err error) error {
	if _, goesOn := ordinary(err); goesOn {
		return nil
	}
	return err
}

func runRm(inv *invocation) error {
	recursive, force, directories := inv.flag("-r"), inv.flag("-f"), inv.flag("-d")
	if len(inv.operands()) == 0 && !force {
		return inv.usage(inv.name(), "at least one PATH")
	}
	return inv.eachReviewed(inv.operands(), func(inv *invocation, operand string) (int, error) {
		bound, err := bindWritePath(inv, operand)
		if err != nil {
			return 0, err
		}
		dirs, err := inv.directoriesUnder(bound.Resolved.Abs)
		if err != nil {
			return 0, err
		}
		result, err := inv.owners.Operations.Delete.Delete(inv.ctx, native.DeleteInput{Memory: inv.owners.Revisions.Memory, Paths: []string{bound.Resolved.Abs}, FilesOnly: !recursive && !directories, Recursive: recursive, Force: force, SaveDraftsAfterReview: true}, inv.tc)
		// The owner reports the operand as given and the entries beneath it
		// scope-relative; both map back onto the bound path.
		scope := filepath.ToSlash(bound.Resolved.ScopeRel) + "/"
		for _, deleted := range result.Deleted {
			abs := bound.Resolved.Abs
			if rel, ok := strings.CutPrefix(deleted, scope); ok {
				abs = filepath.Join(abs, filepath.FromSlash(rel))
			}
			kind := "removed"
			if dirs[abs] {
				kind = "removed directory"
			}
			inv.verbose("%s %s", kind, quote(displayed(abs, bound.Resolved.Abs, operand)))
		}
		return len(result.Deleted), err
	})
}

func runRmdir(inv *invocation) error {
	if len(inv.operands()) == 0 {
		return inv.usage(inv.name(), "at least one PATH")
	}
	return inv.eachReviewed(inv.operands(), func(inv *invocation, operand string) (int, error) {
		bound, err := bindWritePath(inv, operand)
		if err != nil {
			return 0, err
		}
		info, found, err := bound.Lookup(false)
		if err != nil {
			return 0, selectionError(operand, err)
		}
		if !found {
			inv.fail(operand, projectpaths.UtilityMessage(syscall.ENOENT))
			return 0, nil
		}
		if !info.Mode.IsDir() {
			inv.fail(operand, projectpaths.UtilityMessage(syscall.ENOTDIR))
			return 0, nil
		}
		result, err := inv.owners.Operations.Delete.Delete(inv.ctx, native.DeleteInput{Memory: inv.owners.Revisions.Memory, Paths: []string{bound.Resolved.Abs}, DirectoriesOnly: true, SaveDraftsAfterReview: true}, inv.tc)
		if errornode.Same(err, syscall.ENOTDIR) {
			inv.fail(operand, projectpaths.UtilityMessage(syscall.ENOTDIR))
			return 0, nil
		}
		return len(result.Deleted), err
	})
}

func runMv(inv *invocation) error {
	sources, dest, err := inv.sourcesAndDestination()
	if err != nil {
		return err
	}
	noClobber := inv.flag("-n")
	if err := inv.reviewRuledOperands(api.SourceChangeOpRename, sources, true, dest.into(noClobber)); err != nil {
		return err
	}
	return inv.each(sources, func(operand string) (int, error) {
		source, err := bindWritePath(inv, operand)
		if err != nil {
			return 0, err
		}
		to := dest.entry(source.Resolved.Abs)
		result, err := inv.owners.Operations.Move.Move(inv.ctx, native.MoveInput{Memory: inv.owners.Revisions.Memory, Pairs: []native.FilePair{{From: source.Resolved.Abs, To: to}}, NoClobber: noClobber, Directories: true, SaveDraftsAfterReview: true}, inv.tc)
		if len(result.Moved) > 0 {
			inv.verbose("renamed %s -> %s", quote(operand), quote(destinationDisplay(dest.operand, dest.abs, to)))
		}
		return len(result.Moved) + len(result.DestinationCopied), err
	})
}

func runCp(inv *invocation) error {
	sources, dest, err := inv.sourcesAndDestination()
	if err != nil {
		return err
	}
	archive := inv.flag("-a")
	recursive, noClobber, preserve := inv.flag("-r") || archive, inv.flag("-n"), inv.flag("-p") || archive
	operation, err := inv.owners.Operations.Copy.Begin(native.CopyInput{Recursive: recursive, NoClobber: noClobber, Preserve: preserve, MaxFileBytes: inv.owners.limit("recursive_mutation_bytes")}, inv.owners.Revisions.Memory)
	if err != nil {
		return err
	}
	defer operation.Close()
	if err := inv.reviewRuledOperands(api.SourceChangeOpCreate, sources, recursive, dest.into(noClobber)); err != nil {
		return err
	}
	err = inv.each(sources, func(operand string) (int, error) {
		source, err := inv.bindInput(operand)
		if err != nil {
			return 0, err
		}
		if archive {
			if err := inv.refuseLinks(operand, source.Resolved.Abs); err != nil {
				return 0, err
			}
		}
		if info, err := os.Lstat(source.Resolved.Abs); err == nil && info.IsDir() && !recursive {
			inv.fail(operand, "-r not specified; omitting directory")
			return 0, nil
		}
		if pin, pinErr := inv.owners.Revisions.DeclareLaunchInput(inv.ctx, inv.tc, source.Resolved.Abs); pinErr == nil && pin.Mode == toolcontract.PublishedDiskRevision {
			_ = inv.recordPin(pin)
		}
		to, err := inv.destinationEntry(dest, source.Resolved.Abs)
		if err != nil {
			return 0, err
		}
		result, err := operation.CopyPair(inv.ctx, native.FilePair{From: source.Resolved.Abs, To: to}, inv.tc)
		shown := destinationDisplay(dest.operand, dest.abs, to)
		for _, copied := range result.Copied {
			inv.verbose("%s -> %s", quote(displayed(copied.From, source.Resolved.Abs, operand)), quote(displayed(copied.To, to, shown)))
		}
		return result.Effects, err
	})
	return inv.copied(err, 1)
}

func runMkdir(inv *invocation) error {
	if len(inv.operands()) == 0 {
		return inv.usage(inv.name(), "at least one PATH")
	}
	mode, modeSet := inv.value("-m")
	if modeSet && mode == "" {
		return inv.usage("-m", "an octal permission mode")
	}
	parents := inv.flag("-p")
	if err := inv.reviewRuledOperands(api.SourceChangeOpWrite, inv.operands(), false, inPlace); err != nil {
		return err
	}
	return inv.each(inv.operands(), func(operand string) (int, error) {
		bound, err := inv.bind(operand, true)
		if err != nil {
			return 0, err
		}
		if !parents {
			if _, err := os.Lstat(bound.Resolved.Abs); err == nil {
				inv.fail(operand, projectpaths.UtilityMessage(syscall.EEXIST))
				return 0, nil
			}
			if info, err := os.Stat(filepath.Dir(bound.Resolved.Abs)); err != nil || !info.IsDir() {
				inv.fail(operand, projectpaths.UtilityMessage(syscall.ENOENT))
				return 0, nil //nolint:nilerr // A missing parent settles mkdir as an ordinary command failure before entering the write door.
			}
		}
		// The owner reports the requested directory; -pv also names each
		// missing parent it creates, outermost first.
		var missing []string
		for dir := bound.Resolved.Abs; ; dir = filepath.Dir(dir) {
			if _, err := os.Lstat(dir); err == nil || filepath.Dir(dir) == dir {
				break
			}
			missing = append([]string{dir}, missing...)
		}
		created, err := inv.owners.Operations.Mkdir.Mkdir(inv.ctx, native.MkdirInput{Paths: []string{bound.Resolved.Abs}, Mode: mode}, inv.tc)
		if created.Effects > 0 {
			for _, dir := range missing {
				inv.verbose("mkdir: created directory %s", quote(ancestorDisplay(dir, bound.Resolved.Abs, operand)))
			}
		}
		return created.Effects, err
	})
}

// ancestorDisplay names a created parent of PATH as the matching prefix of
// the operand, as mkdir -pv does.
func ancestorDisplay(dir, boundAbs, operand string) string {
	rel, err := filepath.Rel(dir, boundAbs)
	if err != nil || rel == "." {
		return operand
	}
	shown := strings.TrimSuffix(operand, "/")
	for range strings.Split(rel, string(filepath.Separator)) {
		shown = strings.TrimSuffix(path.Dir(shown), "/")
	}
	return shown
}

func runChmod(inv *invocation) error {
	operands := inv.operands()
	if len(operands) < 2 {
		return inv.usage(inv.name(), "MODE PATH ...")
	}
	mode := operands[0]
	return inv.eachReviewed(operands[1:], func(inv *invocation, operand string) (int, error) {
		bound, err := inv.bind(operand, true)
		if err != nil {
			return 0, err
		}
		results, err := inv.owners.Operations.Chmod.Chmod(inv.ctx, []string{bound.Resolved.Abs}, mode, inv.tc)
		return len(results), err
	})
}

// runTouch creates missing files through the pinned write door and sets the
// current time on existing ones through the timestamp metadata operation.
// -a and -m restrict the update to the access or modification time.
func runTouch(inv *invocation) error {
	if len(inv.operands()) == 0 {
		return inv.usage(inv.name(), "at least one PATH")
	}
	now := time.Now().In(datetext.Zone(inv.request.Environment))
	accessAt, modifyAt, ok, err := inv.touchTimes(now)
	if err != nil || !ok {
		return err
	}
	explicit := !accessAt.Equal(now) || !modifyAt.Equal(now)
	access, modify := &accessAt, &modifyAt
	if inv.flag("-a") && !inv.flag("-m") {
		modify = nil
	}
	if inv.flag("-m") && !inv.flag("-a") {
		access = nil
	}
	noCreate := inv.flag("-c")
	return inv.eachReviewed(inv.operands(), func(inv *invocation, operand string) (int, error) {
		bound, err := inv.bind(operand, true)
		if err != nil {
			return 0, err
		}
		if _, err := os.Lstat(bound.Resolved.Abs); err == nil {
			changed, err := inv.owners.Operations.Times.SetTimes(inv.ctx, []string{bound.Resolved.Abs}, access, modify, inv.tc)
			return len(changed), err
		}
		if noCreate {
			return 0, nil
		}
		target, err := inv.capture(bound.Resolved.Abs, operand)
		if err != nil {
			return 0, err
		}
		if target.pin.Mode != toolcontract.AbsentRevision {
			changed, err := inv.owners.Operations.Times.SetTimes(inv.ctx, []string{bound.Resolved.Abs}, access, modify, inv.tc)
			return len(changed), err
		}
		if _, err := inv.owners.publish(inv.ctx, inv.tc, target, []byte{}, evidence.FileChange{Kind: evidence.FileWritten}); err != nil {
			return 0, err
		}
		if explicit {
			if _, err := inv.owners.Operations.Times.SetTimes(inv.ctx, []string{bound.Resolved.Abs}, access, modify, inv.tc); err != nil {
				return 1, err
			}
		}
		return 1, nil
	})
}

// touchTimes resolves -t, -d or -r into the access and modification times;
// without them both are the invocation's captured clock. -t and -d read in
// the program's TZ. ok is false after a malformed time was reported on
// stderr, as touch reports it.
func (inv *invocation) touchTimes(now time.Time) (time.Time, time.Time, bool, error) {
	stamp, hasStamp := inv.value("-t")
	date, hasDate := inv.value("-d")
	reference, hasReference := inv.value("-r")
	invalid := func(value string) (time.Time, time.Time, bool, error) {
		_, _ = fmt.Fprintf(inv.stderr, "touch: invalid date format '%s'\n", value)
		inv.status = 1
		return now, now, false, nil
	}
	switch {
	case btoi(hasStamp)+btoi(hasDate)+btoi(hasReference) > 1:
		return now, now, false, inv.usage(inv.name(), "at most one of -t, -d and -r")
	case hasStamp:
		t, ok := parseStamp(stamp, now)
		if !ok {
			return invalid(stamp)
		}
		return t, t, true, nil
	case hasDate:
		t, err := datetext.Parse(date, now, now.Location())
		if err != nil {
			return invalid(date)
		}
		return t, t, true, nil
	case hasReference:
		bound, err := inv.bind(reference, false)
		if err != nil {
			return now, now, false, err
		}
		info, err := os.Stat(bound.Resolved.Abs)
		if err != nil {
			return now, now, false, inv.usage(reference, "an existing reference file")
		}
		accessed, ok := fseffect.AccessTime(info)
		if !ok {
			accessed = info.ModTime()
		}
		return accessed, info.ModTime(), true, nil
	}
	return now, now, true, nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// runChown applies the existing ownership policy to OWNER[:GROUP], each a name,
// a number or "current"; an omitted group keeps each file's group.
func runChown(inv *invocation) error {
	operands := inv.operands()
	if len(operands) < 2 {
		return inv.usage(inv.name(), "OWNER[:GROUP] PATH ...")
	}
	owner, group, hasGroup := strings.Cut(operands[0], ":")
	if owner == "" || (hasGroup && group == "") {
		return inv.usage(operands[0], "OWNER[:GROUP]")
	}
	if !hasGroup {
		group = "current"
	}
	uid, gid, err := native.ResolveChownIdentities(owner, group)
	if err != nil {
		return err
	}
	if !hasGroup {
		gid = -1
	}
	return inv.eachReviewed(operands[1:], func(inv *invocation, operand string) (int, error) {
		bound, err := inv.bind(operand, true)
		if err != nil {
			return 0, err
		}
		results, err := inv.owners.Operations.Chown.Chown(inv.ctx, native.ChownInput{Paths: []string{bound.Resolved.Abs}, UID: uid, GID: gid}, inv.tc)
		return len(results), err
	})
}

func (inv *invocation) capture(abs, operand string) (pinnedTarget, error) {
	return inv.owners.captureDestination(inv.ctx, inv.tc, inv.request.Invocation.Identity.ExecutionID, abs, operand)
}

// runTee captures every destination before reading stdin, copies stdin to
// stdout, and publishes each destination only after stdin completes.
// Standalone single-file text invocations with project documents route through
// conversational WriteConversational admission before any pinned capture or
// person-draft autosave.
func runTee(inv *invocation) error {
	appendMode := inv.flag("-a")
	var boundFiles, operands []string
	var fields commandprogram.Fields
	var streamWriters []io.WriteCloser
	defer func() {
		for _, w := range streamWriters {
			_ = w.Close()
		}
	}()
	for _, operand := range inv.argv.Operands() {
		if writer, ok := operand.ProcessSubstitution().OpenWriter(); ok {
			streamWriters = append(streamWriters, writer)
			continue
		}
		bound, err := inv.paths.Bind(inv.ctx, operand.Value, true)
		if err != nil {
			return err
		}
		if bound.Null {
			continue
		}
		if err := missingFolder(bound.Resolved.Abs, operand.Value); err != nil {
			return err
		}
		boundFiles, operands = append(boundFiles, bound.Resolved.Abs), append(operands, operand.Value)
		fields = append(fields, operand)
	}
	if err := inv.reviewRuledOperands(api.SourceChangeOpWrite, operands, false, inPlace); err != nil {
		return err
	}
	hasStreamWriters := len(streamWriters) > 0
	_, hasDocs := tools.ProjectDocuments(inv.tc)
	standaloneStructuredCandidate := hasDocs && !hasStreamWriters && len(boundFiles) == 1

	var targets []pinnedTarget
	if !standaloneStructuredCandidate {
		for i, abs := range boundFiles {
			target, err := inv.capture(abs, operands[i])
			if err != nil {
				return err
			}
			target.append = appendMode
			targets = append(targets, target)
		}
	}

	maximum := inv.owners.limit("stream_throughput_bytes")
	var data []byte
	var total int64
	buf := make([]byte, 32*1024)
	for {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		n, err := inv.input.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maximum {
				return &commandprogram.StreamLimitError{Limit: "stream_throughput_bytes", Maximum: maximum, Observed: total}
			}
			chunk := buf[:n]
			if len(boundFiles) > 0 || hasStreamWriters {
				data = append(data, chunk...)
			}
			if _, werr := inv.stdout.Write(chunk); werr != nil {
				if len(boundFiles) > 0 || hasStreamWriters {
					inv.uncertain = true
				}
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	for _, w := range streamWriters {
		if _, err := w.Write(data); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
	}
	streamWriters = nil
	if commandprogram.HoldsSecretMark(string(data)) {
		return inv.saveSecretText(fields, appendMode, data)
	}

	if standaloneStructuredCandidate {
		isTextPayload := utf8.Valid(data) && !bytes.ContainsRune(data, 0)
		if isTextPayload {
			res, err := inv.owners.applyWrite(inv.ctx, inv.tc, native.WriteInput{
				Path:       boundFiles[0],
				Content:    string(data),
				Append:     appendMode,
				Memory:     inv.owners.Revisions.Memory,
				Admission:  native.WriteConversational,
				RecordBase: inv.recordPin,
			}, &evidence.FileChange{Kind: evidence.FileWritten, Program: true})
			if err != nil {
				return err
			}
			if res.Accepted || res.Saved {
				inv.effects++
			}
			return nil
		}
		// Binary / non-UTF-8 payload falls back to pinned byte publication.
		target, err := inv.capture(boundFiles[0], operands[0])
		if err != nil {
			return err
		}
		target.append = appendMode
		if _, err := inv.owners.publish(inv.ctx, inv.tc, target, data, evidence.FileChange{Kind: evidence.FileWritten, Program: true}); err != nil {
			return err
		}
		inv.effects++
		return nil
	}

	for _, target := range targets {
		if _, err := inv.owners.publish(inv.ctx, inv.tc, target, data, evidence.FileChange{Kind: evidence.FileWritten, Program: true}); err != nil {
			return err
		}
		inv.effects++
	}
	return nil
}

// saveSecretText saves text with secrets through the shell's redirect, whose
// approval names the secrets and the file.
func (inv *invocation) saveSecretText(files commandprogram.Fields, appends bool, data []byte) error {
	operator := ">"
	if appends {
		operator = ">>"
	}
	for _, file := range files {
		if inv.redirects == nil {
			return inv.usage(file.Value, "a text without secrets")
		}
		statement := inv.request.Statement
		stage, err := inv.redirects.Open(inv.ctx, commandprogram.OutputDestination{
			Invocation: commandprogram.NextExecution(inv.request.Invocation, string(statement.ID), statement.Span),
			Redirect:   commandsurface.ProgramRedirect{SyntaxLocation: commandsurface.SyntaxLocation{ID: statement.ID, Span: file.Span}, Operator: operator, Descriptor: -1},
			Target:     file, Check: inv.request.Check, Marks: inv.request.Marks,
		})
		if err != nil {
			return err
		}
		if _, err := stage.Write(data); err != nil {
			return errors.Join(err, stage.Abandon(context.WithoutCancel(inv.ctx)))
		}
		if _, err := stage.Publish(inv.ctx); err != nil {
			inv.uncertain = true
			return err
		}
		inv.effects++
	}
	return nil
}

const mktempAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// runMktemp creates a uniquely named file or directory in the session's real
// TMPDIR, the directory child processes receive, and prints its absolute path.
func runMktemp(inv *invocation) error {
	dir, err := inv.paths.TemporaryDirectory(inv.ctx)
	if err != nil {
		return err
	}
	template := "tmp.XXXXXXXXXX"
	if prefix, ok := inv.value("-t"); ok {
		template = prefix + ".XXXXXXXXXX"
	}
	operands := inv.operands()
	if len(operands) > 1 {
		return inv.usage(operands[1], "at most one TEMPLATE")
	}
	if len(operands) == 1 {
		template = operands[0]
	}
	if strings.ContainsRune(template, '/') || strings.ContainsRune(template, filepath.Separator) {
		return inv.usage(template, "a file name template; mktemp creates in the session TMPDIR")
	}
	stem := strings.TrimRight(template, "X")
	if len(template)-len(stem) < 3 {
		return inv.usage(template, "a template ending in at least three X characters")
	}
	name, err := randomName(stem, len(template)-len(stem))
	if err != nil {
		return err
	}
	abs := filepath.Join(dir, name)
	if inv.flag("-d") {
		created, err := inv.owners.Operations.Mkdir.Mkdir(inv.ctx, native.MkdirInput{Paths: []string{abs}, Mode: "700"}, inv.tc)
		inv.effects += created.Effects
		if err != nil {
			return err
		}
	} else {
		target, err := inv.capture(abs, name)
		if err != nil {
			return err
		}
		if target.pin.Mode != toolcontract.AbsentRevision {
			return inv.usage(name, "an unused temporary name")
		}
		// A temporary file is private to its owner, as mktemp creates it.
		target.mode = 0o600
		if _, err := inv.owners.publish(inv.ctx, inv.tc, target, []byte{}, evidence.FileChange{Kind: evidence.FileWritten}); err != nil {
			return err
		}
		inv.effects++
	}
	_, err = io.WriteString(inv.stdout, abs+"\n")
	return err
}

func randomName(stem string, n int) (string, error) {
	random := make([]byte, n)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	for i := range random {
		random[i] = mktempAlphabet[int(random[i])%len(mktempAlphabet)]
	}
	return stem + string(random), nil
}
