package scratchexport

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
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
// and digest inside session scratch.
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
	dest.DisplayPath = scratchVirtualPrefix + destRel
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

// ProvenanceStore persists and verifies origin/custody metadata inside session
// scratch so normal scratch retention removes both working copy and provenance.
type ProvenanceStore struct{}

// Record writes rec atomically to the session scratch provenance store.
func (ProvenanceStore) Record(scratchRoot string, rec OriginRecord) error {
	if strings.TrimSpace(rec.SessionID) == "" || strings.TrimSpace(rec.RelPath) == "" {
		return fmt.Errorf("%w: session and relative path are required", ErrInvalidDestination)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal provenance record: %w", err)
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: scratchRoot, Rel: filepath.FromSlash(provenanceRelPath(rec.RelPath))},
		Source:   bytes.NewReader(data),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

// Load reads the recorded OriginRecord for relPath and checks session ownership.
func (ProvenanceStore) Load(scratchRoot, sessionID, relPath string) (OriginRecord, bool, error) {
	dest, err := NormalizeDestination(relPath)
	if err != nil {
		return OriginRecord{}, false, err
	}
	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return OriginRecord{}, false, err
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(provenanceRelPath(dest.RelPath))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return OriginRecord{}, false, nil
		}
		return OriginRecord{}, false, err
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return OriginRecord{}, false, err
	}
	var rec OriginRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return OriginRecord{}, false, fmt.Errorf("%w: corrupt provenance record: %v", ErrProvenanceMismatch, err)
	}
	if rec.SessionID != strings.TrimSpace(sessionID) {
		return OriginRecord{}, false, ErrSessionMismatch
	}
	return rec, true, nil
}

// Inspect verifies relPath against its recorded OriginRecord. If the file was
// edited, appended, overwritten, replaced, or linked, ExactMappingValid is
// invalidated while conservative external/untrusted custody is preserved.
func (s ProvenanceStore) Inspect(scratchRoot, sessionID, relPath string, verifyDigest bool) (CustodyAssessment, error) {
	dest, err := NormalizeDestination(relPath)
	if err != nil {
		return CustodyAssessment{}, err
	}
	rec, found, err := s.Load(scratchRoot, sessionID, dest.RelPath)
	if err != nil || !found {
		return CustodyAssessment{Found: false}, err
	}

	root, err := fseffect.OpenReadRoot(scratchRoot)
	if err != nil {
		return CustodyAssessment{}, err
	}
	defer func() { _ = root.Close() }()

	mutated := false
	st, statErr := root.Stat(dest.RelPath, false, nil)
	if statErr != nil || !st.Mode.IsRegular() || (st.POSIX && st.Links > 1) {
		mutated = true
	} else {
		f, openErr := root.Open(dest.RelPath)
		if openErr != nil {
			mutated = true
		} else {
			info, infoErr := f.Stat()
			liveVersion, verErr := captureFileVersion(filepath.Join(scratchRoot, filepath.FromSlash(dest.RelPath)), info)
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

	if mutated {
		custody := CustodyOpaque
		if rec.ExternalUntrusted {
			if rec.Custody == CustodyMixed {
				custody = CustodyMixed
			} else {
				custody = CustodyExternal
			}
		}
		return CustodyAssessment{
			Found:             true,
			Mutated:           true,
			ExactMappingValid: false,
			ExternalUntrusted: rec.ExternalUntrusted,
			Custody:           custody,
			SourceURLs:        append([]string(nil), rec.SourceURLs...),
			Record:            rec,
		}, nil
	}

	return CustodyAssessment{
		Found:             true,
		Mutated:           false,
		ExactMappingValid: rec.ExactMappingValid,
		ExternalUntrusted: rec.ExternalUntrusted,
		Custody:           rec.Custody,
		SourceURLs:        append([]string(nil), rec.SourceURLs...),
		Record:            rec,
	}, nil
}

// InvalidateExactMapping marks an existing provenance record as derived/mutated,
// clearing exact source mappings while preserving conservative external custody.
func (s ProvenanceStore) InvalidateExactMapping(scratchRoot, sessionID, relPath string) error {
	rec, found, err := s.Load(scratchRoot, sessionID, relPath)
	if err != nil || !found {
		return err
	}
	rec.ExactMappingValid = false
	if !rec.ExternalUntrusted {
		rec.Custody = CustodyOpaque
	}
	for i := range rec.Ranges {
		rec.Ranges[i].ExactMapping = false
	}
	return s.Record(scratchRoot, rec)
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
