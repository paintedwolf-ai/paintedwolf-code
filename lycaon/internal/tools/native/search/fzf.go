package search

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"runtime"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/nativeutility"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
)

func runFzf(inv *invocation) error {
	rawArgs := make([]string, 0, len(inv.request.Argv))
	for _, f := range inv.request.Argv {
		rawArgs = append(rawArgs, f.Value)
	}

	env := inv.owners.FzfEnv
	if env == nil {
		env = map[string]string{}
	}
	var optFileBytes []byte
	if path := env["FZF_DEFAULT_OPTS_FILE"]; path != "" {
		bound, err := inv.paths.Bind(inv.ctx, path, false)
		if err != nil {
			return err
		}
		data, err := inv.capture(bound)
		if err != nil {
			return err
		}
		optFileBytes = data
	}

	classified, err := ClassifyFzfInvocation(rawArgs, env, optFileBytes, true)
	if err != nil {
		return inv.usage("", err.Error())
	}
	opts := classified.Options

	if opts.Help {
		_, err := inv.out.WriteString(fzf.HostUsageText())
		return err
	}
	if opts.Version {
		_, err := inv.out.WriteString(fzf.HostVersion() + "\n")
		return err
	}

	switch classified.Mode {
	case FzfModeInteractive:
		return runFzfInteractive(inv, classified)
	case FzfModeEffect:
		return runFzfEffect(inv, classified)
	}

	if opts.Filter == nil {
		return runFzfInteractive(inv, classified)
	}
	return runFzfFilter(inv, opts)
}

func runFzfInteractive(inv *invocation, classified FzfClassification) error {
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

func runFzfEffect(inv *invocation, classified FzfClassification) error {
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
		Dispatch:    inv.dispatch,
	})
	return applyFzfPortResult(inv, res, err)
}

func applyFzfPortResult(inv *invocation, res toolcontract.ProducerResult, err error) error {
	if err != nil {
		return err
	}
	inv.status = res.Status
	inv.effects = res.EffectCertainty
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
	trimCR := runtime.GOOS == "windows"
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

	if opts.Tail > 0 {
		if err := readFzfTail(inv, delim, trimCR, recordMax, opts.Tail, processRecord); err != nil {
			return err
		}
	} else {
		if err := readFzfRecords(inv, delim, trimCR, recordMax, processRecord); err != nil {
			return err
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
	reader := bufio.NewReaderSize(inv.input, 64<<10)
	var buf []byte
	var index int32

	for {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		chunk, err := reader.ReadSlice(delim)
		if errors.Is(err, bufio.ErrBufferFull) {
			if int64(len(buf))+int64(len(chunk)) > recordMax {
				return tools.CommandLimitExceeded("record_bytes", recordMax, int64(len(buf))+int64(len(chunk)))
			}
			buf = append(buf, chunk...)
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}

		var rec []byte
		if len(buf) > 0 {
			if int64(len(buf))+int64(len(chunk)) > recordMax {
				return tools.CommandLimitExceeded("record_bytes", recordMax, int64(len(buf))+int64(len(chunk)))
			}
			buf = append(buf, chunk...)
			rec = buf
			buf = buf[:0]
		} else {
			rec = chunk
		}

		if errors.Is(err, io.EOF) && len(rec) == 0 {
			return nil
		}

		if len(rec) > 0 && rec[len(rec)-1] == delim {
			rec = rec[:len(rec)-1]
			if trimCR && len(rec) > 0 && rec[len(rec)-1] == '\r' {
				rec = rec[:len(rec)-1]
			}
		}
		if int64(len(rec)) > recordMax {
			return tools.CommandLimitExceeded("record_bytes", recordMax, int64(len(rec)))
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
		copied := bytes.Clone(raw)
		if copied == nil {
			copied = []byte{}
		}
		addBytes := int64(len(copied)) + 32
		if !full {
			if mem != nil {
				if err := mem.ReserveBytes(inv.ctx, addBytes); err != nil {
					return err
				}
				held += addBytes
			}
			ring = append(ring, fzfTailEntry{index: index, data: copied})
			if len(ring) == tail {
				full = true
				pos = 0
			}
			return nil
		}
		oldBytes := int64(len(ring[pos].data)) + 32
		if delta := addBytes - oldBytes; delta > 0 && mem != nil {
			if err := mem.ReserveBytes(inv.ctx, delta); err != nil {
				return err
			}
			held += delta
		} else if delta < 0 && mem != nil {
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
