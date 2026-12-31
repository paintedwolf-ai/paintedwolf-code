package sourceview

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/readcaps"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

// Access selects the byte budget and rejection codes for one file load.
type Access uint8

const (
	// AccessRead loads within readcaps.MaxFileBytes.
	AccessRead Access = iota
	// AccessMutate loads a mutation base within readcaps.MaxMutationBytes, the
	// bound that retained versions, checkpoints, and editor documents share.
	AccessMutate
	// AccessCommand bounds operations that genuinely need a complete command input.
	AccessCommand
)

// MaxBytes is the raw byte budget for a project file loaded with this access.
func (a Access) MaxBytes() int64 {
	if a == AccessCommand {
		catalog, err := toolcontract.ReadOnlyLanguageV1()
		if err != nil {
			return 0
		}
		for _, limit := range catalog.Language.Limits {
			if limit.ID == "whole_file_bytes" {
				return limit.Maximum
			}
		}
		return 0
	}
	if a == AccessMutate {
		return readcaps.MaxMutationBytes
	}
	return readcaps.MaxFileBytes
}

// SizeReject reports a file or proposed content above maxBytes. size is the
// measured lower bound; zero means a decoder stopped before measuring.
func (a Access) SizeReject(tool, path string, size, maxBytes int64) error {
	if a == AccessCommand {
		return &toolrejection.ToolReject{Code: policycode.CommandLimitExceeded, Data: map[string]any{"command": tool, "path": path, "limit_id": "whole_file_bytes", "resource_unit": "bytes", "maximum": maxBytes, "observed": size}}
	}
	code := policycode.ReadFileTooLarge
	if a == AccessMutate {
		code = policycode.EditFileTooLarge
	}
	data := map[string]any{"tool": tool, "path": path, "max_file_bytes": maxBytes}
	if size > 0 {
		data["size"] = size
	}
	return &toolrejection.ToolReject{Code: code, Data: data}
}

// MutationSizeReject reports mutation content above readcaps.MaxMutationBytes.
func MutationSizeReject(tool, path string, size int64) error {
	return AccessMutate.SizeReject(tool, path, size, readcaps.MaxMutationBytes)
}

// ReadContentCapped loads one bounded regular file. compressed marks a
// resolved path that blobstore.Store wrote as a zstd frame — set only from
// projectpaths.Resolved.Compressed, a directory-scoped fact, never from
// sniffing the file's bytes.
func ReadContentCapped(tool string, access Access, loc fseffect.Location, displayPath string, compressed bool, maxBytes int64) ([]byte, error) {
	return ReadContentCappedFromRoot(tool, access, nil, loc, displayPath, compressed, maxBytes)
}

// ReadContentCappedFromRoot loads one bounded regular file using an already
// held ReadRoot when provided, or opening loc.Root when root is nil.
func ReadContentCappedFromRoot(tool string, access Access, root *fseffect.ReadRoot, loc fseffect.Location, displayPath string, compressed bool, maxBytes int64) ([]byte, error) {
	body, _, err := readContentWithStatCappedFromRoot(tool, access, root, loc, displayPath, compressed, maxBytes)
	return body, err
}

// ReadContentWithStatCapped binds content and identity to the same opened descriptor.
func ReadContentWithStatCapped(tool string, access Access, loc fseffect.Location, displayPath string, compressed bool, maxBytes int64) ([]byte, FileStatFacts, error) {
	return readContentWithStatCappedFromRoot(tool, access, nil, loc, displayPath, compressed, maxBytes)
}

func readContentWithStatCappedFromRoot(tool string, access Access, root *fseffect.ReadRoot, loc fseffect.Location, displayPath string, compressed bool, maxBytes int64) ([]byte, FileStatFacts, error) {
	var (
		f   *os.File
		err error
	)
	if root != nil {
		f, err = root.Open(loc.Rel)
	} else {
		f, err = fseffect.OpenRead(loc)
	}
	if err != nil {
		return nil, FileStatFacts{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, FileStatFacts{}, err
	}
	if info.IsDir() {
		return nil, FileStatFacts{}, DirectoryReject(displayPath)
	}
	stat := extractFileStatFacts(info)
	if compressed {
		body, err := readCompressedContentCapped(tool, access, f, displayPath, maxBytes)
		stat.Size = int64(len(body))
		return body, stat, err
	}
	size := info.Size()
	if size > maxBytes {
		return nil, stat, access.SizeReject(tool, displayPath, size, maxBytes)
	}
	if size >= 0 && size <= 64<<10 {
		buf := make([]byte, size+1)
		n, readErr := io.ReadFull(f, buf)
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			stat.Size = int64(n)
			return buf[:n], stat, nil
		}
		if readErr != nil {
			return nil, stat, readErr
		}
		rest, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1-int64(n)))
		buf = append(buf[:n], rest...)
		if int64(len(buf)) > maxBytes {
			return nil, stat, access.SizeReject(tool, displayPath, int64(len(buf)), maxBytes)
		}
		if rerr != nil {
			return nil, stat, rerr
		}
		stat.Size = int64(len(buf))
		return buf, stat, nil
	}
	body, err := readPlainContentCapped(tool, access, f, displayPath, maxBytes)
	stat.Size = int64(len(body))
	return body, stat, err
}

func readPlainContentCapped(tool string, access Access, r io.Reader, path string, maxBytes int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if int64(len(body)) > maxBytes {
		return nil, access.SizeReject(tool, path, int64(len(body)), maxBytes)
	}
	if err != nil {
		return nil, err
	}
	return body, nil
}

func readCompressedContentCapped(tool string, access Access, r io.Reader, path string, maxBytes int64) ([]byte, error) {
	body, err := zstdcodec.ReadBounded(r, maxBytes)
	if errors.Is(err, zstdcodec.ErrDecodedLimit) {
		return nil, access.SizeReject(tool, path, 0, maxBytes)
	}
	if err != nil {
		return nil, fmt.Errorf("decompress body: %w", err)
	}
	return body, nil
}

// FileStatFacts binds served content to its open descriptor.
type FileStatFacts struct {
	Size, ModTimeNS int64
	Ino, Dev        uint64
}

func extractFileStatFacts(info os.FileInfo) FileStatFacts {
	if info == nil {
		return FileStatFacts{}
	}
	facts := FileStatFacts{Size: info.Size(), ModTimeNS: info.ModTime().UnixNano()}
	if observed := fspath.ObserveFile(info); observed.Known {
		facts.Ino, facts.Dev = observed.Identity.Inode, observed.Identity.Device
	}
	return facts
}
