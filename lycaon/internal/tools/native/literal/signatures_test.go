package literal

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func expectedShortFallback(data []byte) identification {
	if len(data) == 0 {
		return identifyEmpty
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return identifyData
	}
	for _, b := range data {
		if b >= utf8.RuneSelf {
			return identifyText
		}
	}
	return identifyASCII
}

// TestFileIdentifiesTheVersionedCorpus runs every corpus fixture: complete
// headers identify, truncated headers never fabricate their format.
func TestFileIdentifiesTheVersionedCorpus(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "catalog", err)
	var raw struct {
		FileSignatures struct {
			Fixtures []struct {
				ID          string `json:"id"`
				InputHex    string `json:"input_hex"`
				Description string `json:"description"`
				MIME        string `json:"mime"`
				Expected    string `json:"expected"`
			} `json:"fixtures"`
		} `json:"file_signatures"`
	}
	testutil.FailErr(t, "decode signatures", json.Unmarshal(catalog.Contracts["signatures"], &raw))
	owners := newHarness(t, nil).owners
	if len(raw.FileSignatures.Fixtures) < 20 {
		t.Fatalf("corpus fixtures = %d", len(raw.FileSignatures.Fixtures))
	}
	headers := map[string]bool{}
	shorts := map[string]bool{}
	shortDataCount, shortTextCount := 0, 0
	for _, fixture := range raw.FileSignatures.Fixtures {
		data, err := hex.DecodeString(fixture.InputHex)
		testutil.FailErr(t, fixture.ID, err)
		got := owners.signatures.identify(data)
		switch {
		case fixture.Description != "":
			if stem, ok := strings.CutSuffix(fixture.ID, "-header"); ok {
				headers[stem] = true
			}
			if got.description != fixture.Description || got.mime != fixture.MIME {
				t.Errorf("%s = %+v, want %s / %s", fixture.ID, got, fixture.Description, fixture.MIME)
			}
		case strings.HasPrefix(fixture.Expected, "data/application/octet-stream"):
			if stem, ok := strings.CutSuffix(fixture.ID, "-short"); ok {
				shorts[stem] = true
			}
			want := expectedShortFallback(data)
			if want == identifyData {
				shortDataCount++
			} else if want == identifyASCII || want == identifyText {
				shortTextCount++
			}
			if got != want {
				t.Errorf("%s truncated header = %+v, want %+v", fixture.ID, got, want)
			}
		default:
			t.Errorf("%s has no expectation", fixture.ID)
		}
	}
	if shortDataCount == 0 || shortTextCount == 0 {
		t.Fatalf("short corpus fixtures must cover both binary (%d) and text (%d) fallbacks", shortDataCount, shortTextCount)
	}
	for stem := range headers {
		if !shorts[stem] {
			t.Errorf("header fixture %s-header has no paired %s-short fixture", stem, stem)
		}
	}
	for stem := range shorts {
		if !headers[stem] {
			t.Errorf("short fixture %s-short has no paired %s-header fixture", stem, stem)
		}
	}
}

// TestFileStructuralSignatures checks the structural forms the corpus names.
func TestFileStructuralSignatures(t *testing.T) {
	owners := newHarness(t, nil).owners
	tar := make([]byte, 512)
	copy(tar, "member.txt")
	copy(tar[257:], "ustar\x0000")
	for i := 148; i < 156; i++ {
		tar[i] = ' '
	}
	sum := 0
	for _, b := range tar {
		sum += int(b)
	}
	copy(tar[148:], []byte(strings.Repeat("0", 6-len(itoa8(sum)))+itoa8(sum)+"\x00 "))
	pe := make([]byte, 128)
	copy(pe, "MZ")
	binary.LittleEndian.PutUint32(pe[0x3c:], 0x40)
	copy(pe[0x40:], "PE\x00\x00")
	dos := make([]byte, 128)
	copy(dos, "MZ")
	fat := make([]byte, 32)
	binary.BigEndian.PutUint32(fat, 0xcafebabe)
	binary.BigEndian.PutUint32(fat[4:], 2)
	java := append([]byte(nil), fat...)
	binary.BigEndian.PutUint32(java[4:], 0x00000034)
	mach32 := make([]byte, 32)
	binary.BigEndian.PutUint32(mach32, 0xcefaedfe)
	mach64be := make([]byte, 32)
	binary.BigEndian.PutUint32(mach64be, 0xfeedfacf)
	brokenTar := append([]byte(nil), tar...)
	brokenTar[0] = 'X'
	for name, c := range map[string]struct {
		data []byte
		want identification
	}{
		"tar":          {tar, identifyTar},
		"tar checksum": {brokenTar, identifyData},
		"pe":           {pe, identification{description: "PE executable (validated PE offset/signature required)", mime: "application/vnd.microsoft.portable-executable"}},
		"dos stub":     {dos, identifyData},
		"fat":          {fat, identifyMachOU},
		"java class":   {java, identifyData},
		"macho32":      {mach32, identifyMachO},
		"macho64 be":   {mach64be, identifyMachO64},
		"gif87":        {[]byte("GIF87a..."), identifyGIF87},
		"empty":        {nil, identifyEmpty},
		"text":         {[]byte("héllo\n"), identifyText},
		"nul text":     {[]byte("a\x00b"), identifyData},
	} {
		if got := owners.signatures.identify(c.data); got != c.want {
			t.Errorf("%s = %+v, want %+v", name, got, c.want)
		}
	}
}

func itoa8(n int) string {
	if n == 0 {
		return "0"
	}
	var out []byte
	for n > 0 {
		out = append([]byte{byte('0' + n%8)}, out...)
		n /= 8
	}
	return string(out)
}

func TestHelpAndContractLimitsMatchProgramConstants(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "catalog", err)

	// P3197: PE header offset limit in signatures.json matches FileHeaderBytes (64 KiB)
	// and peExecutable enforces that same ceiling even on larger slices.
	var sigContract struct {
		FileSignatures struct {
			StructuralValidation string `json:"structural_validation"`
		} `json:"file_signatures"`
	}
	testutil.FailErr(t, "decode signatures contract", json.Unmarshal(catalog.Contracts["signatures"], &sigContract))
	wantPELimit := fmt.Sprintf("<=%dKiB", FileHeaderBytes>>10)
	if !strings.Contains(sigContract.FileSignatures.StructuralValidation, wantPELimit) {
		t.Fatalf("signatures structural_validation = %q, want %q", sigContract.FileSignatures.StructuralValidation, wantPELimit)
	}

	peAtLimit := make([]byte, FileHeaderBytes)
	copy(peAtLimit, "MZ")
	atOff := uint32(FileHeaderBytes - 24)
	binary.LittleEndian.PutUint32(peAtLimit[0x3c:], atOff)
	copy(peAtLimit[atOff:], "PE\x00\x00")
	if !peExecutable(peAtLimit) {
		t.Fatalf("peExecutable rejected PE header ending at FileHeaderBytes (%d)", FileHeaderBytes)
	}

	peOverLimit := make([]byte, FileHeaderBytes+64)
	copy(peOverLimit, "MZ")
	overOff := uint32(FileHeaderBytes - 23)
	binary.LittleEndian.PutUint32(peOverLimit[0x3c:], overOff)
	copy(peOverLimit[overOff:], "PE\x00\x00")
	if peExecutable(peOverLimit) {
		t.Fatalf("peExecutable accepted PE header past FileHeaderBytes (%d)", FileHeaderBytes)
	}

	// P3191: archive command notes state the real language.json extract caps.
	var maxEntries, maxBytes int64
	for _, lim := range catalog.Language.Limits {
		switch lim.ID {
		case "archive_extract_entries":
			maxEntries = lim.Maximum
		case "archive_extract_bytes":
			maxBytes = lim.Maximum
		}
	}
	wantCaps := fmt.Sprintf("%d entries/%d MiB", maxEntries, maxBytes>>20)
	archiveCmds := map[string]bool{"tar": true, "unzip": true, "zip": true, "gzip": true, "gunzip": true, "zcat": true}
	checked := 0
	for _, cmd := range catalog.Commands {
		if !archiveCmds[cmd.Name] {
			continue
		}
		checked++
		if !strings.Contains(cmd.Notes, wantCaps) {
			t.Errorf("command %q notes missing real extract caps %q: %s", cmd.Name, wantCaps, cmd.Notes)
		}
	}
	if checked != len(archiveCmds) {
		t.Fatalf("checked %d archive commands, want %d", checked, len(archiveCmds))
	}
}
