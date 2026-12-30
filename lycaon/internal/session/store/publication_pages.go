package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
)

// Both the pre-write journal and the staged publication page the entire
// payload, including addresses. An archive can name one source many times.
type programPublicationHeader struct {
	Target           evidence.ProgramProvenanceTarget `json:"target"`
	ProgramID        string                           `json:"program_id,omitempty"`
	DirectWriteID    string                           `json:"direct_write_id,omitempty"`
	Tool             string                           `json:"tool,omitempty"`
	UntrustedContent bool                             `json:"untrusted_content,omitempty"`
	PageCount        int                              `json:"page_count"`
	OriginCount      int                              `json:"origin_count"`
}

type publicationPayload struct {
	ObservedURLs []string                       `json:"observed_urls,omitempty"`
	URLSets      [][]string                     `json:"url_sets,omitempty"`
	Origins      []compactFileOrigin            `json:"origins"`
	Announced    []evidence.AnnouncedUnpackFile `json:"announced,omitempty"`
}

type compactFileOrigin struct {
	Path                string         `json:"p"`
	URLSet              *int           `json:"u"`
	Folder              bool           `json:"f,omitempty"`
	External            bool           `json:"e,omitempty"`
	ObservedCustodySeqs map[string]int `json:"s,omitempty"`
}

func (i programPublicationIntent) encode() (string, []string, string, error) {
	if err := i.requireStatedOrigins(); err != nil {
		return "", nil, "", err
	}
	p := i.Provenance
	for _, value := range []string{i.Target.SessionID, i.Target.ChatSessionID, i.Target.ProjectDir, p.ProgramID, p.DirectWriteID, p.Tool} {
		if !utf8.ValidString(value) {
			return "", nil, "", fmt.Errorf("invalid publication identity")
		}
	}
	payload := publicationPayload{
		ObservedURLs: p.ObservedURLs, Announced: p.AnnouncedFiles,
		Origins: make([]compactFileOrigin, 0, len(p.Origins)),
	}
	for _, file := range payload.Announced {
		if !utf8.ValidString(file.AbsPath) || !utf8.ValidString(file.Path) || !validAddresses(file.URLs) {
			return "", nil, "", fmt.Errorf("invalid unpack destination or addresses")
		}
	}
	if !validAddresses(p.ObservedURLs) {
		return "", nil, "", fmt.Errorf("invalid observed addresses")
	}
	sets := make(map[string]int)
	for _, origin := range p.Origins {
		if len(origin.Path) > maxProgramPublicationOriginPageBytes || !utf8.ValidString(origin.Path) || !validAddresses(origin.URLs) {
			return "", nil, "", fmt.Errorf("invalid publication path or addresses")
		}
		key, err := json.Marshal(origin.URLs)
		if err != nil {
			return "", nil, "", err
		}
		idx, found := sets[string(key)]
		if !found {
			idx = len(payload.URLSets)
			payload.URLSets = append(payload.URLSets, origin.URLs)
			sets[string(key)] = idx
		}
		payload.Origins = append(payload.Origins, compactFileOrigin{
			Path: origin.Path, URLSet: &idx, Folder: origin.Folder, External: origin.External, ObservedCustodySeqs: origin.ObservedCustodySeqs,
		})
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", nil, "", err
	}
	var pages []string
	for chunk := range slices.Chunk(body, maxProgramPublicationOriginPageBytes) {
		page, err := json.Marshal(chunk)
		if err != nil {
			return "", nil, "", err
		}
		pages = append(pages, string(page))
	}
	header, err := json.Marshal(programPublicationHeader{
		Target: i.Target, ProgramID: p.ProgramID, DirectWriteID: p.DirectWriteID, Tool: p.Tool,
		UntrustedContent: p.UntrustedContent, OriginCount: len(p.Origins), PageCount: len(pages),
	})
	if err != nil || len(header) > maxProgramPublicationIntentBytes {
		return "", nil, "", fmt.Errorf("invalid program publication header")
	}
	data := string(header)
	return data, pages, programPublicationDigest(data, pages), nil
}

func validAddresses(urls []string) bool {
	for _, u := range urls {
		if !utf8.ValidString(u) {
			return false
		}
	}
	return true
}

func decodeProgramPublicationIntent(headerJSON string, pageRows []db.ListProgramPublicationPagesRow, wantDigest string) (programPublicationIntent, error) {
	pages := make([]string, len(pageRows))
	for i, row := range pageRows {
		if row.PageIndex != int64(i) {
			return programPublicationIntent{}, fmt.Errorf("program publication page %d is missing", i)
		}
		pages[i] = row.PageJson
	}
	return readPublication(headerJSON, pages, wantDigest)
}

func readPublication(headerJSON string, pages []string, digest string) (programPublicationIntent, error) {
	var header programPublicationHeader
	decoder := json.NewDecoder(strings.NewReader(headerJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&header); err != nil {
		return programPublicationIntent{}, fmt.Errorf("read program publication intent: %w", err)
	}
	if len(pages) != header.PageCount || programPublicationDigest(headerJSON, pages) != digest {
		return programPublicationIntent{}, fmt.Errorf("incomplete or damaged program publication")
	}
	var data bytes.Buffer
	for _, page := range pages {
		var chunk []byte
		if err := json.Unmarshal([]byte(page), &chunk); err != nil {
			return programPublicationIntent{}, err
		}
		data.Write(chunk)
	}
	var payload publicationPayload
	decoder = json.NewDecoder(&data)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return programPublicationIntent{}, err
	}
	if payload.Origins == nil || len(payload.Origins) != header.OriginCount {
		return programPublicationIntent{}, fmt.Errorf("incomplete program publication origins")
	}
	origins := make([]evidence.FileOrigin, 0, len(payload.Origins))
	for _, entry := range payload.Origins {
		if entry.URLSet == nil || *entry.URLSet < 0 || *entry.URLSet >= len(payload.URLSets) {
			return programPublicationIntent{}, fmt.Errorf("missing program publication address set")
		}
		origins = append(origins, evidence.FileOrigin{
			Path: entry.Path, URLs: payload.URLSets[*entry.URLSet], Folder: entry.Folder,
			External: entry.External, ObservedCustodySeqs: entry.ObservedCustodySeqs,
		})
	}
	intent := programPublicationIntent{
		Target: header.Target,
		Provenance: evidence.ProgramHTTPProvenance{
			ProgramID: header.ProgramID, DirectWriteID: header.DirectWriteID, Tool: header.Tool,
			UntrustedContent: header.UntrustedContent, ObservedURLs: payload.ObservedURLs,
			Origins: origins, AnnouncedFiles: payload.Announced,
		},
	}
	return intent, intent.requireStatedOrigins()
}
