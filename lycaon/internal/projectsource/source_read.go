package projectsource

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/textfile"
)

// SourceReadMaxBytes bounds the encoded file, including its byte-order mark.
const SourceReadMaxBytes = sourceblob.MaxRevisionContentBytes

var (
	// ErrSourcePathInvalid is an empty or malformed path / line query.
	ErrSourcePathInvalid = errors.New("source path invalid")
	// ErrSourcePathDenied is outside the project sandbox jail.
	ErrSourcePathDenied = errors.New("source path denied")
	// ErrSourceNotFound is a missing path or non-regular file under the jail.
	ErrSourceNotFound = errors.New("source not found")
	// ErrSourceIsDirectory is a directory path where a file is required.
	ErrSourceIsDirectory = errors.New("source path is a directory")
	// ErrSourceBinary rejects binary content where text is required.
	ErrSourceBinary = errors.New("source binary denied")
	// ErrSourceUnsupportedEncoding rejects undecodable text.
	ErrSourceUnsupportedEncoding = errors.New("source unsupported encoding")
	// ErrSourceDecodeAsInvalid rejects an unsupported explicit encoding.
	ErrSourceDecodeAsInvalid = errors.New("source decode-as encoding invalid")
	// ErrSourceNoRoot means the project has no attached folders.
	ErrSourceNoRoot = errors.New("source no project root")
	// ErrSourceRawTooLarge is a raw image over SourceRawMaxBytes (HTTP 413).
	ErrSourceRawTooLarge = errors.New("source raw too large")
	// ErrSourceRawNotImage is a raw request for a non-image payload (HTTP 415).
	ErrSourceRawNotImage = errors.New("source raw not image")
)

// SourceUnsupportedEncodingError names the detected encoding for a 415 refusal.
type SourceUnsupportedEncodingError struct {
	Detected string
}

func (e *SourceUnsupportedEncodingError) Error() string {
	if e == nil || e.Detected == "" {
		return ErrSourceUnsupportedEncoding.Error()
	}
	return ErrSourceUnsupportedEncoding.Error() + ": " + e.Detected
}

func (e *SourceUnsupportedEncodingError) Unwrap() error {
	return ErrSourceUnsupportedEncoding
}

// SourceRevision is exact content from one bounded observation.
type SourceRevision struct {
	Bytes  []byte
	SHA256 string
}

// SourceReadObservation is the host fact behind one source projection.
type SourceReadObservation struct {
	OutsideParentIdentity string
	Path                  string
	RootID                string
	Revision              SourceRevision
	OverLimit             bool
	SizeBytes             int64
	MTime                 time.Time
	MIME                  string
	Writable              bool
	sniff                 []byte
	image                 bool
	decodeAs              string
}

// SourceReadResult is sandbox-validated file content or metadata for GET …/source.
type SourceReadResult struct {
	Path      string
	Content   string
	FileID    string
	VersionID string
	// OverLimit leaves Content empty rather than truncating it.
	OverLimit bool
	// Binary leaves Content empty; images use the raw endpoint.
	Binary    bool
	SizeBytes int64
	MTime     time.Time
	MIME      string
	// SHA256 is the editable text revision used for write conflicts.
	SHA256   string
	RootID   string
	Encoding string
	Writable bool
}

// SourceReadRequest addresses a file within the supplied project's resolved roots.
type SourceReadRequest struct {
	Path   string
	RootID string
	// DecodeAs is a human-selected BOM-less UTF-16 encoding.
	DecodeAs string
}

type sourceReadTarget struct {
	outsideParentIdentity string
	abs, path, rootID     string
	info                  os.FileInfo
}

func resolveSourceReadTarget(p ProjectSource, pathQuery, rootID string) (sourceReadTarget, error) {
	target, file, err := openInternalSourceRead(p, pathQuery, rootID)
	if err != nil {
		return sourceReadTarget{}, err
	}
	_ = file.Close()
	return target, nil
}

func openInternalSourceRead(p ProjectSource, pathQuery, rootID string) (sourceReadTarget, *os.File, error) {
	bases, err := sourceSearchBases(p, rootID)
	if err != nil {
		return sourceReadTarget{}, nil, err
	}
	normalized := false
	isDir := false
	for _, base := range bases {
		abs, path, ok := evidence.ResolveCitationAbs(base.Dir, pathQuery)
		if !ok {
			continue
		}
		normalized = true
		readRoot, rootErr := fseffect.OpenReadRoot(base.Dir)
		if rootErr != nil {
			if errors.Is(rootErr, os.ErrNotExist) {
				continue
			}
			return sourceReadTarget{}, nil, fmt.Errorf("open source root: %w", rootErr)
		}
		file, openErr := readRoot.Open(filepath.FromSlash(path))
		_ = readRoot.Close()
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				continue
			}
			if errors.Is(openErr, fseffect.ErrSymlink) {
				return sourceReadTarget{}, nil, ErrSourcePathDenied
			}
			return sourceReadTarget{}, nil, fmt.Errorf("open source: %w", openErr)
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			return sourceReadTarget{}, nil, fmt.Errorf("stat source: %w", statErr)
		}
		if info.IsDir() {
			_ = file.Close()
			isDir = true
			continue
		}
		if info.Mode().IsRegular() {
			return sourceReadTarget{abs: abs, path: path, rootID: base.RootID, info: info}, file, nil
		}
		_ = file.Close()
	}
	if isDir {
		return sourceReadTarget{}, nil, ErrSourceIsDirectory
	}
	if normalized {
		return sourceReadTarget{}, nil, ErrSourceNotFound
	}
	return sourceReadTarget{}, nil, ErrSourcePathDenied
}

// ObserveProjectSource reads one source fact under the citation jail.
func ObserveProjectSource(p ProjectSource, req SourceReadRequest) (*SourceReadObservation, error) {
	return ObserveProjectSourceBounded(p, req, SourceReadMaxBytes)
}

// ObserveProjectSourceBounded reads one source fact under the citation jail,
// enforcing maxBytes against the opened file's size before reading file bytes.
func ObserveProjectSourceBounded(p ProjectSource, req SourceReadRequest, maxBytes int64) (*SourceReadObservation, error) {
	if p == nil {
		return nil, ErrSourceNoRoot
	}
	pathQuery := strings.TrimSpace(req.Path)
	if pathQuery == "" {
		return nil, ErrSourcePathInvalid
	}
	if len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	if req.DecodeAs != "" && req.DecodeAs != textfile.UTF16LE && req.DecodeAs != textfile.UTF16BE {
		return nil, ErrSourceDecodeAsInvalid
	}
	if maxBytes <= 0 || maxBytes > SourceReadMaxBytes {
		maxBytes = SourceReadMaxBytes
	}

	target, f, err := openSourceRead(p, req.Path, req.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	size := target.info.Size()
	overLimit := size > maxBytes
	if maxBytes < SourceReadMaxBytes && overLimit {
		return &SourceReadObservation{
			OutsideParentIdentity: target.outsideParentIdentity,
			Path:                  target.path,
			OverLimit:             true,
			SizeBytes:             size,
			MTime:                 target.info.ModTime().UTC(),
			RootID:                target.rootID,
			Writable:              SourceFileWritable(uint32(target.info.Mode().Perm())),
		}, nil
	}

	sniffLen := int64(sourceSniffPrefixBytes)
	if size < sniffLen {
		sniffLen = size
	}
	sniffBuf := make([]byte, sniffLen)
	n, err := io.ReadFull(f, sniffBuf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read source: %w", err)
	}
	sniffBuf = sniffBuf[:n]
	mime, image := sniffSourceContent(sniffBuf)
	writable := SourceFileWritable(uint32(target.info.Mode().Perm()))

	observation := &SourceReadObservation{
		OutsideParentIdentity: target.outsideParentIdentity,
		Path:                  target.path,
		OverLimit:             overLimit,
		SizeBytes:             size,
		MTime:                 target.info.ModTime().UTC(),
		MIME:                  mime,
		RootID:                target.rootID,
		Writable:              writable,
		sniff:                 sniffBuf,
		image:                 image,
		decodeAs:              req.DecodeAs,
	}

	var revision []byte
	if !overLimit {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek source revision: %w", err)
		}
		revision = make([]byte, size)
		n, err = io.ReadFull(f, revision)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, fmt.Errorf("read source revision: %w", err)
		}
		revision = revision[:n]
		observation.SizeBytes = int64(len(revision))
		observation.Revision = SourceRevision{Bytes: revision, SHA256: textfile.SHA256(revision)}
	}
	return observation, nil
}

// Project builds the editor-facing result from the observed source fact.
func (o *SourceReadObservation) Project() (*SourceReadResult, error) {
	if o == nil {
		return nil, ErrSourcePathInvalid
	}
	out := &SourceReadResult{
		Path:      o.Path,
		OverLimit: o.OverLimit,
		SizeBytes: o.SizeBytes,
		MTime:     o.MTime,
		MIME:      o.MIME,
		RootID:    o.RootID,
		Writable:  o.Writable,
	}

	// Images use metadata and the raw endpoint.
	if o.image {
		out.Binary = true
		return out, nil
	}

	raw := o.Revision.Bytes
	if o.OverLimit {
		// The bounded sniff may end inside a character; full revisions stay strict.
		raw = textfile.TrimIncompleteTail(o.sniff)
	}
	classify, err := sourceReadClassification(raw, o.decodeAs)
	if err != nil {
		return nil, err
	}
	if classify.Class == textfile.Binary {
		out.Binary = true
		out.MIME = firstNonEmpty(out.MIME, SourceMIMEOctet)
		return out, nil
	}

	// Oversized text retains its detected encoding.
	if o.OverLimit {
		out.Encoding = classify.Encoding
		out.MIME = sourceTextMIME(out.MIME)
		return out, nil
	}

	var doc textfile.UntrustedDocument
	var detection textfile.Detection
	if o.decodeAs != "" {
		doc, detection, err = textfile.OpenAsUTF16WithoutBOM(o.Revision.Bytes, o.decodeAs, textfile.LimitsForRaw(SourceReadMaxBytes))
	} else {
		doc, detection, err = textfile.Open(o.Revision.Bytes, textfile.LimitsForRaw(SourceReadMaxBytes))
	}
	if err != nil {
		if detection.Class == textfile.Unsupported {
			return nil, &SourceUnsupportedEncodingError{Detected: detection.Detected}
		}
		if detection.Class == textfile.Binary {
			out.Binary = true
			out.MIME = firstNonEmpty(out.MIME, SourceMIMEOctet)
			out.Content = ""
			return out, nil
		}
		return nil, &SourceUnsupportedEncodingError{Detected: textfile.Unknown}
	}
	out.Encoding = doc.Encoding()
	out.MIME = sourceTextMIME(out.MIME)
	out.SHA256 = doc.RawSHA256()
	out.Content = doc.Text()
	return out, nil
}

// ReadProjectSource reads and projects one repo-relative file.
func ReadProjectSource(p ProjectSource, req SourceReadRequest) (*SourceReadResult, error) {
	observation, err := ObserveProjectSource(p, req)
	if err != nil {
		return nil, err
	}
	return observation.Project()
}

// sourceReadClassification applies explicit UTF-16 decoding without inference.
func sourceReadClassification(raw []byte, decodeAs string) (textfile.Detection, error) {
	detection := textfile.Classify(raw)
	if decodeAs != "" {
		if detection.Class == textfile.Supported {
			return textfile.Detection{}, ErrSourceDecodeAsInvalid
		}
		return textfile.Detection{Class: textfile.Supported, Encoding: decodeAs}, nil
	}
	if detection.Class == textfile.Unsupported {
		return textfile.Detection{}, &SourceUnsupportedEncodingError{Detected: detection.Detected}
	}
	return detection, nil
}

// SourceRawResult is a jailed image payload for GET …/source/raw.
type SourceRawResult struct {
	Path        string
	RootID      string
	ContentType string
	Bytes       []byte
	SizeBytes   int64
	MTime       time.Time
}

// ReadProjectSourceRaw reads a jailed image payload.
func ReadProjectSourceRaw(p ProjectSource, req SourceReadRequest) (*SourceRawResult, error) {
	if p == nil {
		return nil, ErrSourceNoRoot
	}
	pathQuery := strings.TrimSpace(req.Path)
	if pathQuery == "" {
		return nil, ErrSourcePathInvalid
	}
	if len(p.SourceRoots()) == 0 {
		return nil, ErrSourceNoRoot
	}
	target, f, err := openSourceRead(p, req.Path, req.RootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	size := target.info.Size()
	if size > SourceRawMaxBytes {
		return nil, ErrSourceRawTooLarge
	}

	sniffLen := int64(sourceSniffPrefixBytes)
	if size < sniffLen {
		sniffLen = size
	}
	sniffBuf := make([]byte, sniffLen)
	n, err := io.ReadFull(f, sniffBuf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read source: %w", err)
	}
	sniffBuf = sniffBuf[:n]
	mime, image := sniffSourceContent(sniffBuf)
	if !image || !isSourceImageMIME(mime) {
		return nil, ErrSourceRawNotImage
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("seek source: %w", err)
	}
	buf := make([]byte, size)
	n, err = io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read source: %w", err)
	}
	buf = buf[:n]
	// Revalidate the complete payload before serving image bytes.
	fullMIME, fullImage := sniffSourceContent(buf)
	if !fullImage || !isSourceImageMIME(fullMIME) {
		return nil, ErrSourceRawNotImage
	}
	return &SourceRawResult{
		Path:        target.path,
		RootID:      target.rootID,
		ContentType: fullMIME,
		Bytes:       buf,
		SizeBytes:   size,
		MTime:       target.info.ModTime().UTC(),
	}, nil
}

func sourceSearchBases(p ProjectSource, rootID string) ([]sourceBase, error) {
	roots, err := scopedRootsForSource(p, rootID)
	if err != nil {
		return nil, err
	}
	bases := make([]sourceBase, 0, len(roots))
	for _, root := range roots {
		if root.Outside {
			continue
		}
		bases = append(bases, sourceBase{Dir: root.Path, RootID: root.ID})
	}
	return bases, nil
}

type sourceBase struct {
	Dir    string
	RootID string
}

func scopedRootsForSource(p ProjectSource, rootID string) ([]projectroot.RootRef, error) {
	ordered := orderedRootsForSource(p)
	rootID = strings.TrimSpace(rootID)
	if rootID == "" {
		return ordered, nil
	}
	for _, r := range ordered {
		if r.ID == rootID {
			return []projectroot.RootRef{r}, nil
		}
	}
	return nil, ErrSourceNotFound
}

func orderedRootsForSource(p ProjectSource) []projectroot.RootRef {
	if p == nil || len(p.SourceRoots()) == 0 {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(p.SourceRoots()))
	var primary *projectroot.RootRef
	for i := range p.SourceRoots() {
		r := p.SourceRoots()[i]
		if r.IsPrimary {
			cp := r
			primary = &cp
			continue
		}
		out = append(out, r)
	}
	if primary != nil {
		return append([]projectroot.RootRef{*primary}, out...)
	}
	return append([]projectroot.RootRef{}, p.SourceRoots()...)
}
