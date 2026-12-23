package scratchexport

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
)

// CustodyClass classifies the trust/origin custody of an exported scratch file.
type CustodyClass string

const (
	// CustodyLocal marks host-local or workspace-only trusted origin.
	CustodyLocal CustodyClass = "local"
	// CustodyExternal marks external/untrusted origin (e.g. fetched web or search data).
	CustodyExternal CustodyClass = "external"
	// CustodyMixed marks mixed-origin content (both local and external records/ranges).
	CustodyMixed CustodyClass = "mixed"
	// CustodyOpaque marks derived, transformed, or unverified bytes that cannot
	// support exact source evidence mapping.
	CustodyOpaque CustodyClass = "opaque"
)

// FileVersion binds provenance metadata to one concrete regular file version.
type FileVersion struct {
	EntryIdentity string                  `json:"entry_identity"`
	Stat          scratch.StatFingerprint `json:"stat"`
}

// RangeProvenance captures per-record or byte-range provenance for mixed-origin
// results. ExactMapping is true only when the range is an unmodified exact copy.
type RangeProvenance struct {
	StartByte    int64        `json:"start_byte,omitempty"`
	EndByte      int64        `json:"end_byte,omitempty"`
	RecordIndex  *int         `json:"record_index,omitempty"`
	SourceHandle string       `json:"source_handle,omitempty"`
	SourceTool   string       `json:"source_tool,omitempty"`
	SourcePath   string       `json:"source_path,omitempty"`
	SourceURL    string       `json:"source_url,omitempty"`
	Custody      CustodyClass `json:"custody"`
	ExactMapping bool         `json:"exact_mapping"`
}

// OriginInput supplies producer-known origin and custody facts before publication.
type OriginInput struct {
	Custody           CustodyClass      `json:"custody"`
	ExternalUntrusted bool              `json:"external_untrusted"`
	SourceHandle      string            `json:"source_handle,omitempty"`
	SourceTool        string            `json:"source_tool,omitempty"`
	SourceURLs        []string          `json:"source_urls,omitempty"`
	ExactMappingValid bool              `json:"exact_mapping_valid"`
	Ranges            []RangeProvenance `json:"ranges,omitempty"`
}

// OriginRecord is the durable provenance record bound to session, file version,
// and digest under host authority (outside writable scratch).
type OriginRecord struct {
	SessionID         string            `json:"session_id"`
	InvocationID      string            `json:"invocation_id"`
	RelPath           string            `json:"rel_path"`
	DisplayPath       string            `json:"display_path"`
	Format            Format            `json:"format"`
	SHA256            string            `json:"sha256"`
	Bytes             int64             `json:"bytes"`
	FileVersion       FileVersion       `json:"file_version"`
	Custody           CustodyClass      `json:"custody"`
	ExternalUntrusted bool              `json:"external_untrusted"`
	SourceHandle      string            `json:"source_handle,omitempty"`
	SourceTool        string            `json:"source_tool,omitempty"`
	SourceURLs        []string          `json:"source_urls,omitempty"`
	ExactMappingValid bool              `json:"exact_mapping_valid"`
	Ranges            []RangeProvenance `json:"ranges,omitempty"`
	PublishedAt       string            `json:"published_at,omitempty"`
}

// CustodyAssessment reports the verified custody state of a scratch file.
// When a file has been mutated, ExactMappingValid is false while conservative
// external/untrusted custody is preserved.
type CustodyAssessment struct {
	Found             bool
	Mutated           bool
	PendingIntent     bool
	ExactMappingValid bool
	ExternalUntrusted bool
	Custody           CustodyClass
	SourceURLs        []string
	Record            OriginRecord
}

// NormalizeOrigin ensures external/untrusted custody is conservatively derived
// from the custody class and all per-record/range entries, even for opaque data.
func NormalizeOrigin(in OriginInput) OriginInput {
	out := in
	if out.Custody == "" {
		out.Custody = CustodyLocal
	}
	hasLocal := out.Custody == CustodyLocal
	hasExternal := out.ExternalUntrusted || out.Custody == CustodyExternal || out.Custody == CustodyMixed || len(out.SourceURLs) > 0

	urlSet := make(map[string]struct{}, len(out.SourceURLs))
	urls := make([]string, 0, len(out.SourceURLs))
	addURL := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" {
			return
		}
		if _, ok := urlSet[u]; !ok {
			urlSet[u] = struct{}{}
			urls = append(urls, u)
		}
	}
	for _, u := range out.SourceURLs {
		addURL(u)
	}

	if len(in.Ranges) > 0 {
		out.Ranges = make([]RangeProvenance, len(in.Ranges))
		for i, r := range in.Ranges {
			if r.Custody == "" {
				r.Custody = out.Custody
			}
			if r.Custody == CustodyExternal || r.Custody == CustodyMixed || strings.TrimSpace(r.SourceURL) != "" {
				hasExternal = true
			}
			if r.Custody == CustodyLocal {
				hasLocal = true
			}
			if out.Custody == CustodyOpaque {
				r.ExactMapping = false
			}
			addURL(r.SourceURL)
			out.Ranges[i] = r
		}
	}

	if hasExternal {
		out.ExternalUntrusted = true
		if out.Custody == CustodyLocal {
			if hasLocal && len(out.Ranges) > 0 {
				out.Custody = CustodyMixed
			} else {
				out.Custody = CustodyExternal
			}
		}
	}
	if out.Custody == CustodyOpaque {
		out.ExactMappingValid = false
	}
	slices.Sort(urls)
	out.SourceURLs = urls
	return out
}

// DeriveFromCopy computes conservative custody for a scratch file copied or
// derived from src. Exact evidence mapping survives ONLY on an observable exact
// byte-for-byte copy from an unmodified exact-mapped source. Any transformation,
// append, overwrite, or opaque subprocess invalidates exact mappings while
// preserving external/untrusted custody.
func DeriveFromCopy(src OriginRecord, destRel string, exactByteMatch bool, newVersion FileVersion, newSHA256 string, newBytes int64) OriginRecord {
	dest := src
	dest.RelPath = destRel
	dest.DisplayPath = projectroot.ScratchAddress(destRel)
	dest.FileVersion = newVersion
	dest.SHA256 = newSHA256
	dest.Bytes = newBytes
	dest.SourceURLs = append([]string(nil), src.SourceURLs...)

	if exactByteMatch && src.ExactMappingValid && newSHA256 != "" && newSHA256 == src.SHA256 && newBytes == src.Bytes {
		dest.Ranges = append([]RangeProvenance(nil), src.Ranges...)
		return dest
	}

	// Conservative downgrade: invalidate all exact mappings, preserve external/mixed custody.
	dest.ExactMappingValid = false
	if src.ExternalUntrusted || src.Custody == CustodyExternal || src.Custody == CustodyMixed {
		dest.ExternalUntrusted = true
		if src.Custody == CustodyMixed {
			dest.Custody = CustodyMixed
		} else {
			dest.Custody = CustodyExternal
		}
	} else {
		dest.Custody = CustodyOpaque
	}
	if len(src.Ranges) > 0 {
		dest.Ranges = make([]RangeProvenance, len(src.Ranges))
		for i, r := range src.Ranges {
			r.ExactMapping = false
			dest.Ranges[i] = r
		}
	}
	return dest
}

// ProvenanceStore persists and verifies host-authoritative origin/custody
// metadata under HostMetaRoot (outside agent-writable session scratch).
type ProvenanceStore struct {
	// intentsRead is a package-private test hook called between the two reads
	// of Inspect.
	intentsRead func()
}

// Record writes rec atomically under hostMetaRoot.
func (ProvenanceStore) Record(hostMetaRoot string, rec OriginRecord) error {
	if strings.TrimSpace(hostMetaRoot) == "" {
		return ErrHostMetaUnavailable
	}
	if strings.TrimSpace(rec.SessionID) == "" || strings.TrimSpace(rec.RelPath) == "" {
		return fmt.Errorf("%w: session and relative path are required", ErrInvalidDestination)
	}
	return writeRecord(hostMetaRoot, provenanceRelPath(rec.RelPath), rec, false)
}

// Load reads the committed OriginRecord for relPath from hostMetaRoot and
// verifies session ownership.
func (ProvenanceStore) Load(hostMetaRoot, sessionID, relPath string) (OriginRecord, bool, error) {
	if strings.TrimSpace(hostMetaRoot) == "" {
		return OriginRecord{}, false, ErrHostMetaUnavailable
	}
	dest, err := scratch.NormalizeDestination(relPath)
	if err != nil {
		return OriginRecord{}, false, err
	}
	var rec OriginRecord
	found, err := readRecord(hostMetaRoot, provenanceRelPath(dest.RelPath), &rec)
	if errors.Is(err, errRecordUnreadable) {
		return OriginRecord{}, false, fmt.Errorf("%w: %w", ErrProvenanceMismatch, err)
	}
	if err != nil || !found {
		return OriginRecord{}, false, err
	}
	if rec.SessionID != strings.TrimSpace(sessionID) {
		return OriginRecord{}, false, ErrSessionMismatch
	}
	return rec, true, nil
}

// Inspect reports where the file at relPath came from. Intents are read before
// the record because an export writes its record before it removes its intent,
// so a visible file always has at least one of them. An export whose file is
// there governs it; otherwise a record that still matches does; otherwise every
// origin the file may have had counts.
func (s ProvenanceStore) Inspect(hostMetaRoot, scratchRoot, sessionID, relPath string, verifyDigest bool) (CustodyAssessment, error) {
	if err := validateHostMetaRoot(hostMetaRoot, scratchRoot); err != nil {
		return CustodyAssessment{}, err
	}
	dest, err := scratch.NormalizeDestination(relPath)
	if err != nil {
		return CustodyAssessment{}, err
	}
	intents, err := intentsForDest(hostMetaRoot, strings.TrimSpace(sessionID), dest.RelPath)
	if err != nil {
		return CustodyAssessment{}, err
	}
	if s.intentsRead != nil {
		s.intentsRead()
	}
	rec, recorded, err := s.Load(hostMetaRoot, sessionID, dest.RelPath)
	if err != nil {
		return CustodyAssessment{}, err
	}
	var possible []OriginRecord
	for _, intent := range intents {
		matches, exists := verifyFileMatchesIntent(scratchRoot, dest.RelPath, intent)
		if !exists {
			continue
		}
		origin := buildOriginRecord(intent, FileVersion{EntryIdentity: intent.StagedIdentity})
		if matches && intent.State != intentFailed {
			return assessOrigin(origin, false, true), nil
		}
		possible = append(possible, origin)
	}
	if recorded {
		committed, err := inspectCommittedRecord(scratchRoot, dest.RelPath, rec, verifyDigest)
		if err != nil || !committed.Mutated || len(possible) == 0 {
			return committed, err
		}
		possible = append(possible, rec)
	}
	if len(possible) == 0 {
		return CustodyAssessment{}, nil
	}
	return assessOrigin(joinOrigins(possible), true, len(intents) > 0), nil
}

// assessOrigin reports rec as it stands, or conservatively when the file no
// longer matches it.
func assessOrigin(rec OriginRecord, mutated, pending bool) CustodyAssessment {
	custody := rec.Custody
	if mutated {
		custody = conservativeMutatedCustody(rec.Custody, rec.ExternalUntrusted)
	}
	return CustodyAssessment{
		Found:             true,
		Mutated:           mutated,
		PendingIntent:     pending,
		ExactMappingValid: rec.ExactMappingValid && !mutated,
		ExternalUntrusted: rec.ExternalUntrusted,
		Custody:           custody,
		SourceURLs:        slices.Clone(rec.SourceURLs),
		Record:            rec,
	}
}

// joinOrigins describes a file that may have come from any of the origins: it
// is external if one of them is, and maps exactly to none.
func joinOrigins(origins []OriginRecord) OriginRecord {
	joined := origins[0]
	joined.SourceURLs = slices.Clone(joined.SourceURLs)
	joined.Ranges, joined.ExactMappingValid = nil, false
	joined.Custody = conservativeMutatedCustody(joined.Custody, joined.ExternalUntrusted)
	for _, other := range origins[1:] {
		joined.ExternalUntrusted = joined.ExternalUntrusted || other.ExternalUntrusted
		joined.SourceURLs = append(joined.SourceURLs, other.SourceURLs...)
		if custody := conservativeMutatedCustody(other.Custody, other.ExternalUntrusted); custody != joined.Custody {
			joined.Custody = CustodyMixed
		}
	}
	slices.Sort(joined.SourceURLs)
	joined.SourceURLs = slices.Compact(joined.SourceURLs)
	return joined
}

func inspectCommittedRecord(scratchRoot, relPath string, rec OriginRecord, verifyDigest bool) (CustodyAssessment, error) {
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return CustodyAssessment{}, err
	}
	defer func() { _ = root.Close() }()

	mutated := false
	st, statErr := root.Stat(relPath, false, nil)
	if statErr != nil || !st.Mode.IsRegular() || (st.POSIX && st.Links > 1) {
		mutated = true
	} else {
		f, openErr := root.Open(relPath)
		if openErr != nil {
			mutated = true
		} else {
			info, infoErr := f.Stat()
			liveVersion, verErr := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(relPath)), info)
			if infoErr != nil || verErr != nil || liveVersion != rec.FileVersion || info.Size() != rec.Bytes {
				mutated = true
			} else if verifyDigest {
				digest, hashErr := hashReader(f)
				if hashErr != nil || digest != rec.SHA256 {
					mutated = true
				}
			}
			_ = f.Close()
		}
	}

	return assessOrigin(rec, mutated, false), nil
}

func conservativeMutatedCustody(base CustodyClass, external bool) CustodyClass {
	if external || base == CustodyExternal || base == CustodyMixed {
		if base == CustodyMixed {
			return CustodyMixed
		}
		return CustodyExternal
	}
	return CustodyOpaque
}

func validateHostMetaRoot(hostMetaRoot, scratchRoot string) error {
	meta := strings.TrimSpace(hostMetaRoot)
	if meta == "" {
		return ErrHostMetaUnavailable
	}
	scratchDir := strings.TrimSpace(scratchRoot)
	if scratchDir == "" {
		return nil
	}
	cleanMeta := filepath.Clean(fspath.CanonicalPath(meta))
	cleanScratch := filepath.Clean(fspath.CanonicalPath(scratchDir))
	rel, err := filepath.Rel(cleanScratch, cleanMeta)
	if err == nil && (rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")) {
		return fmt.Errorf("%w: metadata root must live outside writable session scratch", ErrHostMetaUnavailable)
	}
	return nil
}

func provenanceRelPath(relPath string) string {
	sum := sha256.Sum256([]byte(relPath))
	return provenanceDir + "/" + hex.EncodeToString(sum[:]) + ".json"
}

func captureFileVersion(absPath string, info fs.FileInfo) (FileVersion, error) {
	if info == nil {
		return FileVersion{}, fmt.Errorf("%w: missing file info", ErrProvenanceMismatch)
	}
	identity, err := fspath.EntryIdentity(absPath)
	if err != nil {
		return FileVersion{}, err
	}
	fp, ok := scratch.StatFingerprintFromInfo(info)
	if !ok {
		return FileVersion{}, fmt.Errorf("%w: stat fingerprint unavailable", ErrProvenanceMismatch)
	}
	return FileVersion{EntryIdentity: identity, Stat: fp}, nil
}

func hashReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// InspectFileVersionAndDigest opens a regular file under scratchRoot via a
// rooted descriptor and returns its FileVersion, SHA-256 hex digest, and byte
// length. Symlinks and non-regular files are rejected.
func InspectFileVersionAndDigest(scratchRoot, relPath string) (FileVersion, string, int64, error) {
	dest, err := scratch.NormalizeDestination(relPath)
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(filepath.FromSlash(dest.RelPath))
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	if !info.Mode().IsRegular() {
		return FileVersion{}, "", 0, ErrNonRegularTarget
	}
	ver, err := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(dest.RelPath)), info)
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	sha, err := hashReader(f)
	if err != nil {
		return FileVersion{}, "", 0, err
	}
	return ver, sha, info.Size(), nil
}
