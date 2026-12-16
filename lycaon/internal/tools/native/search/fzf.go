package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	fzfassets "github.com/junegunn/fzf"
	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const fzfReadBufferBytes = 64 << 10

// fzfPreparedPlan is the immutable per-invocation plan frozen during Prepare.
type fzfPreparedPlan struct {
	classified      commandmode.FzfClassification
	optionFilePath  string
	boundOptionPath projectpaths.BoundPath
	hasBoundOption  bool
}

func parseFzfEnv(entries []string) map[string]string {
	if entries == nil {
		return nil
	}
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		env[key] = val
	}
	return env
}

func (o *Owners) prepareFzf(ctx context.Context, paths *projectpaths.ProgramPaths, request commandprogram.OperationRequest, review *commandprogram.ArgvReview) (*fzfPreparedPlan, string, error) {
	rawArgs := make([]string, 0, len(request.Argv))
	for _, f := range request.Argv {
		rawArgs = append(rawArgs, f.Value)
	}

	env := parseFzfEnv(request.Environment)
	var optFilePath string
	var optFileBytes []byte
	var boundOpt projectpaths.BoundPath
	hasBoundOpt := false
	optionFileKnown := env != nil

	if env != nil {
		if path := env["FZF_DEFAULT_OPTS_FILE"]; path != "" {
			target := commandprogram.PathTarget{Path: path, Unresolved: slices.Contains(request.UnresolvedEnvironment, "FZF_DEFAULT_OPTS_FILE")}
			if err := projectpaths.RequireDevicePath(paths, target); err != nil {
				return nil, "", err
			}
			optFilePath = path
			bound, err := paths.Bind(ctx, path, false)
			if err != nil {
				return nil, "", projectpaths.WithPathRejection(err, request.Invocation.Span)
			}
			captured, err := o.Revisions.CaptureBytes(ctx, paths.ToolContext(), bound.Resolved.Abs, o.readBytes())
			if err != nil {
				return nil, "", projectpaths.WithPathRejection(err, request.Invocation.Span)
			}
			optFileBytes = bytes.Clone(captured.Bytes)
			captured.Close()
			boundOpt = bound
			hasBoundOpt = true
			review.PathTargets = append(review.PathTargets, target)
		}
	}

	classified, err := commandmode.ClassifyFzfInvocation(rawArgs, env, optFileBytes, optionFileKnown)
	if err != nil {
		word := ""
		var span toolcontract.SourceSpan
		if len(request.Argv) > 1 {
			word = request.Argv[1].Value
			span = request.Argv[1].Span
		}
		return nil, "", &commandprogram.ArgvError{
			Code:     "COMMAND_OPERAND_INVALID",
			Word:     word,
			Expected: err.Error(),
			Span:     span,
		}
	}

	if opts := classified.Options; opts != nil && opts.HistoryPath != "" {
		target := commandprogram.PathTarget{Path: opts.HistoryPath, Write: true}
		if i := opts.HistoryArgument; i > 0 {
			// The parser reports its 1-based argv index without the command.
			// This maps directly into request.Argv, including attached options.
			field := request.Argv[i]
			target = projectpaths.PhysicalTarget(field.SliceFrom(len(field.Value)-len(opts.HistoryPath)), true)
		} else if opts.HistoryEnvironment {
			target.Unresolved = slices.Contains(request.UnresolvedEnvironment, "FZF_DEFAULT_OPTS")
		}
		review.PathTargets = append(review.PathTargets, target)
	}

	mode := string(commandmode.FzfModeEffect)
	if classified.Known {
		mode = string(classified.Mode)
	}
	return &fzfPreparedPlan{
		classified:      classified,
		optionFilePath:  optFilePath,
		boundOptionPath: boundOpt,
		hasBoundOption:  hasBoundOpt,
	}, mode, nil
}

func runFzf(inv *invocation) error {
	plan := inv.fzfPlan
	if plan == nil {
		return errors.New("fzf invocation is not prepared")
	}
	if !plan.classified.Known {
		return nativeutility.Unsupported(inv.spec, inv.request.Argv[0], "fzf defaults are unavailable or untrusted; cannot run without verified invocation environment")
	}
	if plan.hasBoundOption {
		currentBytes, err := inv.capture(plan.boundOptionPath)
		if err != nil {
			return err
		}
		if err := VerifyOptionFileRevision(plan.classified, currentBytes); err != nil {
			return errors.Join(err, toolrejection.RejectInvalidArguments("COMMAND_OPTION_FILE_CHANGED", map[string]any{
				"command": "fzf",
				"path":    plan.optionFilePath,
				"reason":  err.Error(),
			}))
		}
	}

	opts := plan.classified.Options
	if opts.Help {
		_, err := inv.out.WriteString(fzf.HostUsageText())
		return err
	}
	if opts.Version {
		_, err := inv.out.WriteString(fzf.HostVersion() + "\n")
		return err
	}
	if opts.Bash {
		_, err := inv.out.WriteString(fzfassets.BashScript())
		return err
	}
	if opts.Zsh {
		_, err := inv.out.WriteString(fzfassets.ZshScript())
		return err
	}
	if opts.Fish {
		_, err := inv.out.WriteString(fzfassets.FishScript())
		return err
	}
	if opts.Nushell {
		_, err := inv.out.WriteString(fzfassets.NushellScript())
		return err
	}
	if opts.Man {
		_, err := inv.out.Write(fzfassets.ManPage())
		return err
	}

	switch plan.classified.Mode {
	case commandmode.FzfModeInteractive:
		return runFzfInteractive(inv, plan.classified)
	case commandmode.FzfModeEffect:
		return runFzfEffect(inv, plan.classified)
	case commandmode.FzfModeReadOnly:
	}

	if opts.Filter == nil {
		return runFzfInteractive(inv, plan.classified)
	}
	return runFzfFilter(inv, opts)
}

func runFzfInteractive(inv *invocation, classified commandmode.FzfClassification) error {
	if inv.owners.FzfTerminal == nil {
		return nativeutility.Unsupported(inv.spec, inv.request.Argv[0], "interactive fzf requires an admitted terminal port (use -f/--filter for non-interactive filtering)")
	}
	res, err := inv.owners.FzfTerminal.RunInteractive(inv.ctx, FzfTerminalRequest{
		Options:        classified.Options,
		Classification: classified,
		Streams: commandprogram.Streams{
			Input:  io.NopCloser(inv.input),
			Output: inv.out,
			Error:  inv.stderr,
		},
		ToolContext: inv.tc,
	})
	return applyFzfPortResult(inv, res, err)
}

func runFzfEffect(inv *invocation, classified commandmode.FzfClassification) error {
	if inv.owners.FzfEffect == nil {
		return nativeutility.Unsupported(inv.spec, inv.request.Argv[0], "effect-capable fzf requires an admitted effect port")
	}
	res, err := inv.owners.FzfEffect.RunEffect(inv.ctx, FzfEffectRequest{
		Options:        classified.Options,
		Classification: classified,
		Streams: commandprogram.Streams{
			Input:  io.NopCloser(inv.input),
			Output: inv.out,
			Error:  inv.stderr,
		},
		ToolContext: inv.tc,
		Paths:       inv.paths,
		Dispatch:    inv.dispatch,
		RunFilter: func(_ context.Context) error {
			return runFzfFilter(inv, classified.Options)
		},
	})
	return applyFzfPortResult(inv, res, err)
}

func applyFzfPortResult(inv *invocation, res toolcontract.ProducerResult, err error) error {
	if res.EffectCertainty != "" {
		inv.effects = res.EffectCertainty
	}
	if err != nil {
		return err
	}
	if res.Status >= 0 {
		inv.status = res.Status
	}
	if res.PublicationBasis == toolcontract.NativeComparisonPublication {
		inv.noMatchPublishes = true
	}
	return nil
}

func runFzfFilter(inv *invocation, opts *fzf.HostOptions) error {
	inv.noMatchPublishes = true

	matcher, err := fzf.NewHostMatcher(opts, *opts.Filter)
	if err != nil {
		return inv.usage("", err.Error())
	}

	printSep := "\n"
	if opts.PrintZero {
		printSep = "\x00"
	}
	if opts.PrintQuery {
		if err := inv.out.text(*opts.Filter, printSep); err != nil {
			return err
		}
	}

	slabBytes := fzf.SlabBytes()
	if mem := inv.owners.Revisions.Memory; mem != nil {
		release, err := mem.Reserve(inv.ctx, slabBytes)
		if err != nil {
			return err
		}
		defer release()
	}
	slab := fzf.NewHostSlab()

	var ansiState *fzf.HostANSIState
	if opts.Ansi {
		ansiState = &fzf.HostANSIState{}
	}

	recordMax := inv.owners.limit("record_bytes")
	if recordMax <= 0 {
		recordMax = 1 << 20
	}
	delim := byte('\n')
	trimCR := (hostos.Host{}).Conventions().CRLFLineEndings
	if opts.ReadZero {
		delim = 0
		trimCR = false
	}

	writeRecord := func(out []byte) error {
		if _, err := inv.out.Write(out); err != nil {
			return err
		}
		_, err := inv.out.WriteString(printSep)
		return err
	}

	spills := inv.owners.Spills
	if spills == nil {
		localSpills := &textutil.Spills{}
		defer func() { _ = localSpills.Close() }()
		spills = localSpills
	}

	useSorter := matcher.ShouldSort() || matcher.Tac()
	var sorter *fzfSorter
	if useSorter {
		memLimit := inv.owners.limit("sort_memory_bytes")
		fanIn := int(inv.owners.limit("sort_merge_fan_in"))
		sorter = newFzfSorter(inv.ctx, inv.owners.Revisions.Memory, inv.owners.Admission, spills, matcher.Tac(), memLimit, recordMax, fanIn)
		defer sorter.close()
	}

	matched := false
	processRecord := func(raw []byte, index int32) error {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		res := matcher.Match(raw, index, slab, ansiState)
		if !res.Matched {
			return nil
		}
		matched = true
		if sorter != nil {
			sortKey := res.SortKey
			if !matcher.ShouldSort() {
				sortKey = 0
			}
			return sorter.add(fzfScoredRecord{
				sortKey: sortKey,
				index:   int64(res.Index),
				output:  []byte(res.Output),
			})
		}
		return writeRecord([]byte(res.Output))
	}

	usedTypedPipe := false
	if opts.Tail == 0 && inv.owners.PlanMode != PlanModeForceOff {
		if cons, ok := inv.rawInput.(commandprogram.TypedPipeConsumer); ok {
			spec := extractFzfPushdownSpec(inv, opts, *opts.Filter, recordMax, inv.owners.OnPipelinePlan)
			if recv, accepted := cons.NegotiateTypedConsumer(inv.ctx, spec); accepted {
				usedTypedPipe = true
				for {
					rec, nextErr := recv.Next(inv.ctx)
					if errors.Is(nextErr, io.EOF) {
						break
					}
					if nextErr != nil {
						_ = recv.Close()
						return nextErr
					}
					if err := processRecord(rec.Raw, rec.Index); err != nil {
						_ = recv.Close()
						return err
					}
				}
			}
		}
	}

	if !usedTypedPipe {
		if opts.Tail > 0 {
			if err := readFzfTail(inv, delim, trimCR, recordMax, opts.Tail, processRecord); err != nil {
				return err
			}
		} else {
			if err := readFzfRecords(inv, delim, trimCR, recordMax, processRecord); err != nil {
				return err
			}
		}
	}

	if sorter != nil {
		if err := sorter.emit(writeRecord); err != nil {
			return err
		}
	}

	if !matched {
		inv.status = 1
	}
	return nil
}

func readFzfRecords(inv *invocation, delim byte, trimCR bool, recordMax int64, handle func([]byte, int32) error) error {
	mem := inv.owners.Revisions.Memory
	if mem != nil {
		releaseReader, err := mem.Reserve(inv.ctx, fzfReadBufferBytes)
		if err != nil {
			return err
		}
		defer releaseReader()
	}
	reader := bufio.NewReaderSize(inv.input, fzfReadBufferBytes)

	var buf []byte
	var bufHeld int64
	defer func() {
		if mem != nil && bufHeld > 0 {
			mem.ReleaseBytes(bufHeld)
		}
	}()

	appendScratch := func(p []byte) error {
		if len(p) == 0 {
			return nil
		}
		need := len(buf) + len(p)
		if need > cap(buf) {
			nextCap := max(need, cap(buf)*2)
			maxCap := int(recordMax) + 2
			if maxCap > 0 && nextCap > maxCap {
				nextCap = max(need, maxCap)
			}
			delta := int64(nextCap - cap(buf))
			if mem != nil && delta > 0 {
				if err := mem.ReserveBytes(inv.ctx, delta); err != nil {
					return err
				}
				bufHeld += delta
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		buf = append(buf, p...)
		return nil
	}

	var index int32
	extraCR := int64(0)
	if trimCR {
		extraCR = 1
	}

	for {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		chunk, err := reader.ReadSlice(delim)
		if errors.Is(err, bufio.ErrBufferFull) {
			if int64(len(buf))+int64(len(chunk)) > recordMax+extraCR {
				return tools.CommandLimitExceeded("record_bytes", recordMax, int64(len(buf))+int64(len(chunk)))
			}
			if growErr := appendScratch(chunk); growErr != nil {
				return growErr
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}

		if errors.Is(err, io.EOF) && len(buf) == 0 && len(chunk) == 0 {
			return nil
		}

		// Strip trailing delimiter (and Windows CR) before checking payload length
		// so exact-at-cap records at a 64 KiB ReadSlice boundary succeed consistently.
		hasDelim := len(chunk) > 0 && chunk[len(chunk)-1] == delim
		if hasDelim {
			chunk = chunk[:len(chunk)-1]
		}
		if hasDelim && trimCR {
			if len(chunk) > 0 && chunk[len(chunk)-1] == '\r' {
				chunk = chunk[:len(chunk)-1]
			} else if len(chunk) == 0 && len(buf) > 0 && buf[len(buf)-1] == '\r' {
				buf = buf[:len(buf)-1]
			}
		}

		payloadLen := int64(len(buf)) + int64(len(chunk))
		if payloadLen > recordMax {
			return tools.CommandLimitExceeded("record_bytes", recordMax, payloadLen)
		}

		var rec []byte
		if len(buf) > 0 {
			if growErr := appendScratch(chunk); growErr != nil {
				return growErr
			}
			rec = buf
			buf = buf[:0]
		} else {
			rec = chunk
		}

		if err := handle(rec, index); err != nil {
			return err
		}
		index++
		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

type fzfTailEntry struct {
	index int32
	data  []byte
}

func readFzfTail(inv *invocation, delim byte, trimCR bool, recordMax int64, tail int, handle func([]byte, int32) error) error {
	ring := make([]fzfTailEntry, 0, min(tail, 1024))
	pos := 0
	full := false
	mem := inv.owners.Revisions.Memory
	var held int64
	defer func() {
		if mem != nil && held > 0 {
			mem.ReleaseBytes(held)
		}
	}()

	err := readFzfRecords(inv, delim, trimCR, recordMax, func(raw []byte, index int32) error {
		addBytes := int64(len(raw)) + 32
		if !full {
			if mem != nil {
				if err := mem.ReserveBytes(inv.ctx, addBytes); err != nil {
					return err
				}
				held += addBytes
			}
			copied := bytes.Clone(raw)
			if copied == nil {
				copied = []byte{}
			}
			ring = append(ring, fzfTailEntry{index: index, data: copied})
			if len(ring) == tail {
				full = true
				pos = 0
			}
			return nil
		}
		oldBytes := int64(len(ring[pos].data)) + 32
		delta := addBytes - oldBytes
		if delta > 0 && mem != nil {
			if err := mem.ReserveBytes(inv.ctx, delta); err != nil {
				return err
			}
			held += delta
		}
		copied := bytes.Clone(raw)
		if copied == nil {
			copied = []byte{}
		}
		if delta < 0 && mem != nil {
			mem.ReleaseBytes(-delta)
			held += delta
		}
		ring[pos] = fzfTailEntry{index: index, data: copied}
		pos = (pos + 1) % tail
		return nil
	})
	if err != nil {
		return err
	}

	if !full {
		for _, entry := range ring {
			if err := handle(entry.data, entry.index); err != nil {
				return err
			}
		}
		return nil
	}
	for i := range tail {
		entry := ring[(pos+i)%tail]
		if err := handle(entry.data, entry.index); err != nil {
			return err
		}
	}
	return nil
}
