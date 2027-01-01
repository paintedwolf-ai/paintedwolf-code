package mutation

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// runGzip replaces each PATH with PATH.gz; the original is removed through
// the recoverable delete only after the compressed file is published. -c
// writes to stdout and keeps inputs, -k keeps inputs, -f replaces an existing
// output, -d decompresses and -l lists. Without PATH it filters stdin.
func runGzip(inv *invocation) error {
	if inv.flag("-d") || inv.flag("-t") {
		return runGunzip(inv)
	}
	level := inv.gzipLevel()
	if inv.flag("-l") {
		return inv.gzipList()
	}
	if len(inv.operands()) == 0 {
		data, err := inv.stdinBounded("archive_create_input_bytes")
		if err != nil {
			return err
		}
		compressed, err := gzipMember(data, "", time.Time{}, level)
		if err != nil {
			return err
		}
		_, err = inv.stdout.Write(compressed)
		return err
	}
	compress := func(inv *invocation, operand string) ([]byte, toolcontract.ExecutionRevision, string, error) {
		data, modified, pin, absPath, err := inv.captureGzipInput(operand, inv.owners.limit("archive_create_input_bytes"), "archive_create_input_bytes")
		if err != nil {
			return nil, toolcontract.ExecutionRevision{}, "", err
		}
		name := filepath.Base(operand)
		if inv.flag("-n") {
			name, modified = "", time.Time{}
		}
		compressed, err := gzipMember(data, name, modified, level)
		return compressed, pin, absPath, err
	}
	if inv.flag("-c") {
		return inv.each(inv.operands(), func(operand string) (int, error) {
			compressed, _, _, err := compress(inv, operand)
			if err != nil {
				return 0, err
			}
			_, err = inv.stdout.Write(compressed)
			return 0, err
		})
	}
	return inv.replaceEach(func(inv *invocation, operand string) (replacement, toolcontract.ExecutionRevision, string, error) {
		if strings.HasSuffix(operand, ".gz") {
			inv.fail(operand, "already has .gz suffix -- unchanged")
			return replacement{}, toolcontract.ExecutionRevision{}, "", nil
		}
		compressed, pin, absPath, err := compress(inv, operand)
		return replacement{output: operand + ".gz", data: compressed}, pin, absPath, err
	})
}

// gzipMember writes one member as GNU gzip does: the stored name and time of
// a file input, the Unix OS byte, and no name or time for a stream.
func gzipMember(data []byte, name string, modified time.Time, level int) ([]byte, error) {
	var out bytes.Buffer
	gz, err := gzip.NewWriterLevel(&out, level)
	if err != nil {
		return nil, err
	}
	gz.Name, gz.ModTime, gz.OS = name, modified, 3
	if _, err := gz.Write(data); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// gzipLevel is the last of -1 through -9, --fast and --best; GNU and BSD
// gzip both default to 6.
func (inv *invocation) gzipLevel() int {
	level := 6
	for _, item := range inv.argv.Items {
		if item.Option == nil {
			continue
		}
		switch item.Option.Key {
		case "-1":
			level = int(item.Option.Spelling[1] - '0')
		case "--fast":
			level = 1
		case "--best":
			level = 9
		}
	}
	return level
}

func (inv *invocation) stdinBounded(limit string) ([]byte, error) {
	maximum := inv.owners.limit(limit)
	data, err := io.ReadAll(io.LimitReader(inv.input, maximum+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maximum {
		return nil, limitRefusal(limit, "bytes", maximum, int64(len(data)))
	}
	return data, nil
}

// gzipSuffixes are the compressed names gunzip restores, longest first.
var gzipSuffixes = []struct{ compressed, restored string }{{".tgz", ".tar"}, {".gz", ""}}

func gunzipOutput(operand string) (string, bool) {
	for _, suffix := range gzipSuffixes {
		if stem, ok := strings.CutSuffix(operand, suffix.compressed); ok && stem != "" && !strings.HasSuffix(stem, "/") {
			return stem + suffix.restored, true
		}
	}
	return "", false
}

func runGunzip(inv *invocation) error {
	if inv.flag("-l") {
		return inv.gzipList()
	}
	if len(inv.operands()) == 0 {
		if inv.flag("-t") {
			data, err := inv.stdinBounded("archive_input_bytes")
			if err != nil {
				return err
			}
			_, err = inv.gunzipBytes(data)
			return err
		}
		return runZcat(inv)
	}
	testOnly := inv.flag("-t")
	if inv.flag("-c") && !testOnly {
		return runZcat(inv)
	}
	if testOnly {
		return inv.each(inv.operands(), func(operand string) (int, error) {
			if _, _, _, err := inv.gunzipFile(operand); err != nil {
				if _, ok := ordinary(err); ok || toolrejection.AsToolReject(err) != nil {
					return 0, err
				}
				inv.fail(operand, "invalid compressed data--format violated")
			}
			return 0, nil
		})
	}
	return inv.replaceEach(func(inv *invocation, operand string) (replacement, toolcontract.ExecutionRevision, string, error) {
		output, ok := gunzipOutput(operand)
		if !ok {
			inv.fail(operand, "unknown suffix -- ignored")
			return replacement{}, toolcontract.ExecutionRevision{}, "", nil
		}
		decoded, pin, absPath, err := inv.gunzipFile(operand)
		return replacement{output: output, data: decoded}, pin, absPath, err
	})
}

// gzipList prints GNU gzip -l: compressed and uncompressed sizes, the ratio
// of bytes saved beyond the header and trailer, and the restored name.
func (inv *invocation) gzipList() error {
	operands := inv.operands()
	if len(operands) == 0 {
		return inv.usage(inv.name(), "PATH ... to list")
	}
	_, _ = fmt.Fprintf(inv.stdout, "%19s %19s  ratio uncompressed_name\n", "compressed", "uncompressed")
	var totalIn, totalOut, totalHeader int64
	listed := 0
	err := inv.each(operands, func(operand string) (int, error) {
		data, _, err := inv.readBound(operand, inv.owners.limit("archive_input_bytes"), "archive_input_bytes")
		if err != nil {
			return 0, err
		}
		header, ok := gzipHeaderBytes(data)
		if !ok {
			inv.fail(operand, "not in gzip format")
			return 0, nil
		}
		in := int64(len(data))
		out := int64(binary.LittleEndian.Uint32(data[len(data)-4:]))
		name, ok := gunzipOutput(operand)
		if !ok {
			name = operand
		}
		_, err = fmt.Fprintf(inv.stdout, "%19d %19d %s %s\n", in, out, gzipRatio(out-(in-header), out), name)
		totalIn, totalOut, totalHeader = totalIn+in, totalOut+out, totalHeader+header
		listed++
		return 0, err
	})
	if err == nil && listed > 1 {
		_, err = fmt.Fprintf(inv.stdout, "%19d %19d %s (totals)\n", totalIn, totalOut, gzipRatio(totalOut-(totalIn-totalHeader), totalOut))
	}
	return err
}

// gzipHeaderBytes is the member header length plus the eight trailer bytes.
func gzipHeaderBytes(data []byte) (int64, bool) {
	if len(data) < 18 || data[0] != 0x1f || data[1] != 0x8b || data[2] != 8 {
		return 0, false
	}
	flags, at := data[3], 10
	if flags&0x04 != 0 {
		if at+2 > len(data) {
			return 0, false
		}
		at += 2 + int(binary.LittleEndian.Uint16(data[at:]))
	}
	for _, bit := range []byte{0x08, 0x10} {
		if flags&bit != 0 {
			end := bytes.IndexByte(data[min(at, len(data)):], 0)
			if end < 0 {
				return 0, false
			}
			at += end + 1
		}
	}
	if flags&0x02 != 0 {
		at += 2
	}
	if at+8 > len(data) {
		return 0, false
	}
	return int64(at + 8), true
}

// gzipRatio is GNU gzip's display_ratio: tenths of a percent, signed.
func gzipRatio(num, den int64) string {
	var ratio int64
	switch {
	case den == 0:
	case den < 2147483:
		ratio = 1000 * num / den
	default:
		ratio = num / (den / 1000)
	}
	sign := " "
	if ratio < 0 {
		sign, ratio = "-", -ratio
	}
	return fmt.Sprintf("%s%2d.%1d%%", sign, ratio/10, ratio%10)
}

func (inv *invocation) captureGzipInput(operand string, maximum int64, limit string) ([]byte, time.Time, toolcontract.ExecutionRevision, string, error) {
	bound, err := inv.bind(operand, false)
	if err != nil {
		return nil, time.Time{}, toolcontract.ExecutionRevision{}, "", err
	}
	captured, err := inv.owners.Revisions.CaptureBytes(inv.ctx, inv.tc, bound.Resolved.Abs, maximum)
	if err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.ReadFileTooLarge {
			return nil, time.Time{}, toolcontract.ExecutionRevision{}, "", limitRefusal(limit, "bytes", maximum, maximum+1)
		}
		return nil, time.Time{}, toolcontract.ExecutionRevision{}, "", err
	}
	defer captured.Close()
	data := append([]byte(nil), captured.Bytes...)
	return data, captured.ModTime, captured.Revision, bound.Resolved.Abs, nil
}

func resolveLinkEntry(inv *invocation, operand string) (projectpaths.Resolved, error) {
	parent := filepath.Dir(operand)
	base := filepath.Base(operand)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		bound, err := bindWritePath(inv, operand)
		if err != nil {
			return projectpaths.Resolved{}, err
		}
		return bound.Resolved, nil
	}
	parentBound, err := bindWritePath(inv, parent)
	if err != nil {
		return projectpaths.Resolved{}, err
	}
	resolved := parentBound.Resolved
	resolved.Abs = filepath.Join(parentBound.Resolved.Abs, base)
	scopeRel := base
	if parentBound.Resolved.ScopeRel != "" && parentBound.Resolved.ScopeRel != "." {
		scopeRel = filepath.ToSlash(filepath.Join(parentBound.Resolved.ScopeRel, base))
	}
	resolved.ScopeRel = scopeRel
	if resolved.DisplayPath != "" && resolved.DisplayPath != "." {
		resolved.DisplayPath = filepath.ToSlash(filepath.Join(resolved.DisplayPath, base))
	} else {
		resolved.DisplayPath = scopeRel
	}
	return resolved, nil
}

func (inv *invocation) inspectReplaceLink(operand string) (toolcontract.ExecutionRevision, bool, error) {
	if bound, _, err := inv.paths.BindEntry(inv.ctx, operand); err == nil && !bound.Null {
		return native.CaptureResolvedLinkRevision(bound.Resolved)
	}
	resolved, err := resolveLinkEntry(inv, operand)
	if err != nil {
		return toolcontract.ExecutionRevision{}, false, err
	}
	return native.CaptureResolvedLinkRevision(resolved)
}

func (inv *invocation) gunzipFile(operand string) ([]byte, toolcontract.ExecutionRevision, string, error) {
	data, _, pin, absPath, err := inv.captureGzipInput(operand, inv.owners.limit("archive_input_bytes"), "archive_input_bytes")
	if err != nil {
		return nil, toolcontract.ExecutionRevision{}, "", err
	}
	decoded, err := inv.gunzipBytes(data)
	return decoded, pin, absPath, err
}

func (inv *invocation) gunzipBytes(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	return io.ReadAll(&boundedReader{r: gz, maximum: inv.decodeLimit(int64(len(data)))})
}

// replacement is the file that takes an operand's place; without an output the
// operand was reported and stays as it is.
type replacement struct {
	output string
	data   []byte
}

// replaceEach puts what convert makes of each operand in its place: it publishes
// the new file, refusing to replace an existing one unless -f, then recoverably
// removes the operand unless -k. Both are one change to a person, asked about
// once for all operands before the first.
func (inv *invocation) replaceEach(convert func(*invocation, string) (replacement, toolcontract.ExecutionRevision, string, error)) error {
	keep := inv.flag("-k")
	operands := inv.operands()
	type step struct {
		index   int
		operand string
		removes bool
	}
	var steps []step
	for i, operand := range operands {
		steps = append(steps, step{index: i, operand: operand})
		if !keep {
			steps = append(steps, step{index: i, operand: operand, removes: true})
		}
	}
	type preparedEntry struct {
		replacement
		pin     toolcontract.ExecutionRevision
		linkPin toolcontract.ExecutionRevision
		isLink  bool
		absPath string
		ready   bool
	}
	prepared := make([]preparedEntry, len(operands))
	publishes := false
	reviewedCtx, reviewErr := native.ReviewCoupledBatch(inv.ctx, inv.tc, steps, func(tc tools.ToolContext, next step) error {
		preparing := inv.preparing(tc)
		if next.removes {
			if !publishes {
				return nil
			}
			_, _, err := preparing.removeReplaced(next.operand, nil, prepared[next.index].isLink)
			return stopping(err)
		}
		publishes = false
		linkPin, isLink, err := preparing.inspectReplaceLink(next.operand)
		if err != nil {
			return stopping(err)
		}
		if isLink && !inv.flag("-f") {
			return nil
		}
		made, pin, absPath, err := convert(preparing, next.operand)
		if err != nil || made.output == "" {
			return stopping(err)
		}
		if isLink && !keep {
			if err := preparing.linkCanGo(next.operand); err != nil {
				return stopping(err)
			}
		}
		prepared[next.index] = preparedEntry{replacement: made, pin: pin, linkPin: linkPin, isLink: isLink, absPath: absPath, ready: true}
		_, err = preparing.publishCreated(made.output, made.data, []string{absPath}, !inv.flag("-f"))
		err = stopping(err)
		// Preparing stops at the review of a file that would be published.
		publishes = err != nil
		return err
	})
	if reviewErr != nil {
		return reviewErr
	}
	inv.ctx = reviewedCtx
	removedPaths := make(map[string]bool)
	for i, operand := range operands {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		var (
			made    replacement
			pin     toolcontract.ExecutionRevision
			linkPin toolcontract.ExecutionRevision
			isLink  bool
			absPath string
			err     error
		)
		if entry := prepared[i]; entry.ready {
			if verifyErr := inv.owners.Revisions.Verify(inv.ctx, inv.tc, entry.pin); verifyErr != nil {
				if entry.absPath != "" && removedPaths[filepath.Clean(entry.absPath)] {
					var conflict *native.ExecutionRevisionConflict
					if errors.As(verifyErr, &conflict) && conflict.Cause != nil {
						if reason, ok := ordinary(conflict.Cause); ok {
							inv.fail(operand, reason)
							continue
						}
					}
				}
				return verifyErr
			}
			made, pin, linkPin, isLink, absPath = entry.replacement, entry.pin, entry.linkPin, entry.isLink, entry.absPath
		} else {
			linkPin, isLink, err = inv.inspectReplaceLink(operand)
			if err != nil {
				if reason, ok := ordinary(err); ok {
					inv.fail(operand, reason)
					continue
				}
				return err
			}
			if isLink && !inv.flag("-f") {
				inv.fail(operand, "is a symbolic link -- ignored")
				continue
			}
			made, pin, absPath, err = convert(inv, operand)
			if err != nil {
				if reason, ok := ordinary(err); ok {
					inv.fail(operand, reason)
					continue
				}
				return err
			}
			if made.output == "" {
				continue
			}
		}
		if isLink && !keep {
			if err := inv.linkCanGo(operand); err != nil {
				return err
			}
		}
		published, err := inv.publishCreated(made.output, made.data, []string{absPath}, !inv.flag("-f"))
		if err != nil {
			if reason, ok := ordinary(err); ok {
				inv.fail(operand, reason)
				continue
			}
			return err
		}
		if !published || keep {
			continue
		}
		deletePin := pin
		if isLink {
			deletePin = linkPin
		}
		removed, absPath, err := inv.removeReplaced(operand, &deletePin, isLink)
		inv.effects += removed
		if err != nil {
			if reason, ok := ordinary(err); ok {
				inv.fail(operand, reason)
				continue
			}
			return err
		}
		if removed > 0 && absPath != "" {
			removedPaths[filepath.Clean(absPath)] = true
		}
	}
	return nil
}

// linkCanGo refuses a link that its removal would refuse, before the file that
// takes its place exists.
func (inv *invocation) linkCanGo(operand string) error {
	_, err := inv.paths.Bind(inv.ctx, operand, true)
	return err
}

func (inv *invocation) removeReplaced(operand string, expected *toolcontract.ExecutionRevision, expectedLink bool) (int, string, error) {
	var targetAbs string
	if expectedLink {
		resolved, err := resolveLinkEntry(inv, operand)
		if err != nil {
			return 0, "", err
		}
		targetAbs = resolved.Abs
	} else {
		bound, err := bindWritePath(inv, operand)
		if err != nil {
			return 0, "", err
		}
		targetAbs = bound.Resolved.Abs
	}
	result, err := inv.owners.Operations.Delete.Delete(inv.ctx, native.DeleteInput{
		Memory:           inv.owners.Revisions.Memory,
		ExpectedRevision: expected,
		ExpectedLink:     expectedLink,
		Paths:            []string{targetAbs},
		FilesOnly:        true,
	}, inv.tc)
	return len(result.Deleted), targetAbs, err
}

func runZcat(inv *invocation) error {
	if len(inv.operands()) == 0 {
		return inv.gunzipStream(inv.input, -1)
	}
	return inv.each(inv.operands(), func(operand string) (int, error) {
		data, _, err := inv.readBound(operand, inv.owners.limit("archive_input_bytes"), "archive_input_bytes")
		if err != nil {
			return 0, err
		}
		return 0, inv.gunzipStream(bytes.NewReader(data), int64(len(data)))
	})
}
