package mutation

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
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
	compress := func(inv *invocation, operand string) ([]byte, gzipSourceSnapshot, error) {
		data, info, err := inv.readBound(operand, inv.owners.limit("archive_create_input_bytes"), "archive_create_input_bytes")
		if err != nil {
			return nil, gzipSourceSnapshot{}, err
		}
		name, modified := filepath.Base(operand), info.ModTime()
		if inv.flag("-n") {
			name, modified = "", time.Time{}
		}
		compressed, err := gzipMember(data, name, modified, level)
		return compressed, snapshotGzipSource(info, data), err
	}
	if inv.flag("-c") {
		return inv.each(inv.operands(), func(operand string) (int, error) {
			compressed, _, err := compress(inv, operand)
			if err != nil {
				return 0, err
			}
			_, err = inv.stdout.Write(compressed)
			return 0, err
		})
	}
	return inv.replaceEach(func(inv *invocation, operand string) (replacement, gzipSourceSnapshot, error) {
		if strings.HasSuffix(operand, ".gz") {
			inv.fail(operand, "already has .gz suffix -- unchanged")
			return replacement{}, gzipSourceSnapshot{}, nil
		}
		compressed, snap, err := compress(inv, operand)
		return replacement{output: operand + ".gz", data: compressed}, snap, err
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
			if _, _, err := inv.gunzipFile(operand); err != nil {
				if _, ok := ordinary(err); ok || toolrejection.AsToolReject(err) != nil {
					return 0, err
				}
				inv.fail(operand, "invalid compressed data--format violated")
			}
			return 0, nil
		})
	}
	return inv.replaceEach(func(inv *invocation, operand string) (replacement, gzipSourceSnapshot, error) {
		output, ok := gunzipOutput(operand)
		if !ok {
			inv.fail(operand, "unknown suffix -- ignored")
			return replacement{}, gzipSourceSnapshot{}, nil
		}
		decoded, snap, err := inv.gunzipFile(operand)
		return replacement{output: output, data: decoded}, snap, err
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

type gzipSourceSnapshot struct {
	info os.FileInfo
	sha  [32]byte
	size int64
}

func snapshotGzipSource(info os.FileInfo, data []byte) gzipSourceSnapshot {
	return gzipSourceSnapshot{info: info, sha: sha256.Sum256(data), size: int64(len(data))}
}

func (inv *invocation) verifyGzipSource(operand string, snap gzipSourceSnapshot, removedPaths map[string]bool) error {
	bound, err := inv.bindInput(operand)
	if err != nil {
		return err
	}
	display := bound.Resolved.DisplayPath
	if display == "" {
		display = operand
	}
	f, err := bound.Open()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if removedPaths != nil && removedPaths[filepath.Clean(bound.Resolved.Abs)] {
				return err
			}
			return &native.ExecutionRevisionConflict{
				Path:   display,
				Pinned: toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Path: display},
				Cause:  err,
			}
		}
		return err
	}
	defer func() { _ = f.Close() }()
	curInfo, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(snap.info, curInfo) || curInfo.Size() != snap.size || !curInfo.ModTime().Equal(snap.info.ModTime()) {
		return &native.ExecutionRevisionConflict{
			Path:   display,
			Pinned: toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Path: display},
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	var curSHA [32]byte
	copy(curSHA[:], h.Sum(nil))
	if curSHA != snap.sha {
		return &native.ExecutionRevisionConflict{
			Path:   display,
			Pinned: toolcontract.ExecutionRevision{Role: toolcontract.SourceRevision, Path: display},
		}
	}
	return nil
}

func (inv *invocation) gunzipFile(operand string) ([]byte, gzipSourceSnapshot, error) {
	data, info, err := inv.readBound(operand, inv.owners.limit("archive_input_bytes"), "archive_input_bytes")
	if err != nil {
		return nil, gzipSourceSnapshot{}, err
	}
	decoded, err := inv.gunzipBytes(data)
	return decoded, snapshotGzipSource(info, data), err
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
func (inv *invocation) replaceEach(convert func(*invocation, string) (replacement, gzipSourceSnapshot, error)) error {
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
		snap  gzipSourceSnapshot
		ready bool
	}
	prepared := make([]preparedEntry, len(operands))
	publishes := false
	inv.tc = native.ReviewBatch(inv.ctx, inv.tc, steps, func(tc tools.ToolContext, next step) error {
		preparing := inv.preparing(tc)
		if next.removes {
			if !publishes {
				return nil
			}
			_, _, err := preparing.removeReplaced(next.operand)
			return stopping(err)
		}
		publishes = false
		made, snap, err := convert(preparing, next.operand)
		if err != nil || made.output == "" {
			return stopping(err)
		}
		prepared[next.index] = preparedEntry{replacement: made, snap: snap, ready: true}
		_, err = preparing.publishCreated(made.output, made.data, !inv.flag("-f"))
		err = stopping(err)
		// Preparing stops at the review of a file that would be published.
		publishes = err != nil
		return err
	})
	removedPaths := make(map[string]bool)
	for i, operand := range operands {
		if err := inv.ctx.Err(); err != nil {
			return err
		}
		var (
			made replacement
			snap gzipSourceSnapshot
			err  error
		)
		if entry := prepared[i]; entry.ready {
			if verifyErr := inv.verifyGzipSource(operand, entry.snap, removedPaths); verifyErr != nil {
				if reason, ok := ordinary(verifyErr); ok {
					inv.fail(operand, reason)
					continue
				}
				return verifyErr
			}
			made, snap = entry.replacement, entry.snap
		} else {
			made, snap, err = convert(inv, operand)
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
		published, err := inv.publishCreated(made.output, made.data, !inv.flag("-f"))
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
		if verifyErr := inv.verifyGzipSource(operand, snap, nil); verifyErr != nil {
			return verifyErr
		}
		removed, absPath, err := inv.removeReplaced(operand)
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

func (inv *invocation) removeReplaced(operand string) (int, string, error) {
	bound, err := inv.bind(operand, true)
	if err != nil {
		return 0, "", err
	}
	result, err := inv.owners.Operations.Delete.Delete(inv.ctx, native.DeleteInput{Paths: []string{bound.Resolved.Abs}, FilesOnly: true}, inv.tc)
	return len(result.Deleted), bound.Resolved.Abs, err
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
