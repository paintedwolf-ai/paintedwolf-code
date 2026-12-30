package literal

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/commandprogram"
)

// signature is one versioned magic entry from the catalog corpus.
type signature struct {
	Name        string `json:"name"`
	PrefixHex   string `json:"prefix_hex"`
	Description string `json:"description"`
	MIME        string `json:"mime"`
	Minimum     int    `json:"minimum_identification_bytes"`
	prefix      []byte
}

// signatures is the frozen file identification corpus (signatures.json).
type signatures struct {
	Version int         `json:"version"`
	Corpus  []signature `json:"corpus"`
}

func decodeSignatures(raw json.RawMessage) (signatures, error) {
	var wrapper struct {
		FileSignatures json.RawMessage `json:"file_signatures"`
	}
	var out signatures
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return out, err
	}
	if err := json.Unmarshal(wrapper.FileSignatures, &out); err != nil {
		return out, err
	}
	if out.Version != 1 || len(out.Corpus) == 0 {
		return out, fmt.Errorf("unsupported file signature corpus version %d", out.Version)
	}
	for i := range out.Corpus {
		prefix, err := hex.DecodeString(out.Corpus[i].PrefixHex)
		if err != nil {
			return out, fmt.Errorf("signature %s: %w", out.Corpus[i].Name, err)
		}
		out.Corpus[i].prefix = prefix
	}
	return out, nil
}

const mimeCharsetParam = "; charset="

// identification is file's answer: a description and a MIME type.
type identification struct{ description, mime, charset string }

var (
	identifyEmpty   = identification{description: "empty", mime: "application/x-empty"}
	identifyText    = identification{description: "UTF-8 Unicode text", mime: "text/plain", charset: "utf-8"}
	identifyASCII   = identification{description: "ASCII text", mime: "text/plain", charset: "us-ascii"}
	identifyData    = identification{description: "data", mime: "application/octet-stream"}
	identifyTar     = identification{description: "POSIX tar archive", mime: "application/x-tar"}
	identifyGIF87   = identification{description: "GIF image data", mime: "image/gif"}
	identifyMachO   = identification{description: "Mach-O executable", mime: "application/x-mach-binary"}
	identifyMachO64 = identification{description: "Mach-O 64-bit executable", mime: "application/x-mach-binary"}
	identifyMachOU  = identification{description: "Mach-O universal binary", mime: "application/x-mach-binary"}
)

// identify applies the corpus precedence: complete magic or structural
// signatures, then self-identifying encodings, then valid UTF-8 text, then
// opaque data. A truncated known prefix is never reported as that format.
func (s signatures) identify(data []byte) identification {
	if len(data) == 0 {
		return identifyEmpty
	}
	if id, ok := structural(data); ok {
		return id
	}
	for _, entry := range s.Corpus {
		switch entry.Name {
		case "pe":
			if peExecutable(data) {
				return corpusIdentification(entry)
			}
			continue
		case "elf":
			if elfExecutable(data) {
				return corpusIdentification(entry)
			}
			continue
		}
		if len(data) >= max(entry.Minimum, len(entry.prefix)) && bytes.HasPrefix(data, entry.prefix) {
			return corpusIdentification(entry)
		}
	}
	if utf8.Valid(data) && bytes.IndexByte(data, 0) < 0 {
		for _, b := range data {
			if b >= utf8.RuneSelf {
				return identifyText
			}
		}
		return identifyASCII
	}
	return identifyData
}

// structural recognizes the corpus's structural signatures.
func structural(data []byte) (identification, bool) {
	if len(data) >= 6 && bytes.HasPrefix(data, []byte("GIF87a")) {
		return identifyGIF87, true
	}
	if len(data) >= 32 {
		switch binary.BigEndian.Uint32(data) {
		case 0xfeedface, 0xcefaedfe:
			return identifyMachO, true
		case 0xfeedfacf:
			return identifyMachO64, true
		case 0xcafebabe:
			// Java class files share the fat magic; fat headers count architectures.
			if n := binary.BigEndian.Uint32(data[4:]); n > 0 && n < 32 {
				return identifyMachOU, true
			}
		}
	}
	if tarHeader(data) {
		return identifyTar, true
	}
	return identification{}, false
}

// tarHeader checks the ustar magic at offset 257 and the header checksum.
func tarHeader(data []byte) bool {
	if len(data) < 512 || !bytes.Equal(data[257:262], []byte("ustar")) {
		return false
	}
	field := bytes.TrimRight(bytes.TrimLeft(data[148:156], " "), " \x00")
	recorded, err := strconv.ParseUint(string(field), 8, 32)
	if err != nil {
		return false
	}
	sum := uint64(0)
	for i, b := range data[:512] {
		if i >= 148 && i < 156 {
			b = ' '
		}
		sum += uint64(b)
	}
	return sum == recorded
}

func corpusIdentification(entry signature) identification {
	return identification{
		description: entry.Description,
		mime:        entry.MIME,
	}
}

// elfExecutable requires the ELF magic plus valid e_ident class, data encoding,
// and version fields.
func elfExecutable(data []byte) bool {
	if len(data) < 16 || !bytes.HasPrefix(data, []byte{0x7f, 'E', 'L', 'F'}) {
		return false
	}
	class, encoding, version := data[4], data[5], data[6]
	return (class == 1 || class == 2) && (encoding == 1 || encoding == 2) && version == 1
}

// FileHeaderBytes is the maximum prefix read for file signature inspection,
// including the PE header offset ceiling (e_lfanew + 24 <= FileHeaderBytes).
const FileHeaderBytes = 64 << 10

// peExecutable requires MZ, a bounded e_lfanew, the PE signature, and a complete
// 20-byte COFF file header following the signature.
func peExecutable(data []byte) bool {
	if len(data) < 88 || data[0] != 'M' || data[1] != 'Z' {
		return false
	}
	offset := int64(binary.LittleEndian.Uint32(data[0x3c:]))
	return offset >= 0x40 && offset+24 <= FileHeaderBytes && offset+24 <= int64(len(data)) && bytes.Equal(data[offset:offset+4], []byte("PE\x00\x00"))
}

func runFile(inv *invocation) error {
	operands := inv.argv.Operands()
	if len(operands) == 0 {
		return inv.usage("file", "at least one PATH")
	}
	brief, mime := inv.flag("-b"), inv.flag("-i")
	for _, operand := range operands {
		id, ok, err := inv.identifyOperand(operand)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		answer := id.description
		if mime {
			if strings.Contains(id.mime, mimeCharsetParam) {
				answer = id.mime
			} else {
				charset := id.charset
				if charset == "" {
					charset = "binary"
				}
				answer = id.mime + mimeCharsetParam + charset
			}
		}
		if !brief {
			answer = operand.Value + ": " + answer
		}
		if err := inv.out.text(answer + "\n"); err != nil {
			return err
		}
	}
	return nil
}

// identifyOperand reports links and directories from metadata and reads
// content only for other entries.
func (inv *invocation) identifyOperand(field commandprogram.Field) (identification, bool, error) {
	operand := field.Value
	if operand != "-" && !field.ProcessSubstitution().IsInput() {
		st, ok, err := inv.entry(operand, false)
		if err != nil || !ok {
			return identification{}, ok, err
		}
		switch typeLetter(st.Mode) {
		case 'd':
			return identification{description: "directory", mime: "inode/directory"}, true, nil
		case 'l':
			bound, err := inv.paths.Bind(inv.ctx, operand, false)
			if err != nil {
				return identification{}, false, err
			}
			target, err := bound.Readlink()
			if err != nil {
				return identification{}, false, err
			}
			return identification{description: "symbolic link to " + target, mime: "inode/symlink"}, true, nil
		}
	}
	in, err := inv.openField(field, false)
	if err != nil || in == nil {
		return identification{}, false, err
	}
	const headerBytes = FileHeaderBytes + utf8.UTFMax
	if memory := inv.owners.Revisions.Memory; memory != nil {
		release, err := memory.Reserve(inv.ctx, headerBytes+1)
		if err != nil {
			return identification{}, false, err
		}
		defer release()
	}
	header := make([]byte, headerBytes+1)
	n, err := io.ReadFull(in.reader(), header)
	header = header[:n]
	complete := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
	if complete {
		err = nil
	}
	if err != nil {
		return identification{}, false, err
	}
	if !complete {
		header = header[:headerBytes]
		// A bounded header may end inside a valid scalar. Only omit an
		// incomplete trailing scalar; malformed complete bytes still classify as data.
		start := len(header) - 1
		for start > 0 && !utf8.RuneStart(header[start]) {
			start--
		}
		if !utf8.FullRune(header[start:]) {
			header = header[:start]
		}
	}
	return inv.owners.signatures.identify(header), true, nil
}
