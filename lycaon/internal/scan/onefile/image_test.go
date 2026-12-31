package onefile

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/lycaon/lycaon/internal/testutil"
)

func fixtureLauncher() []byte {
	raw := make([]byte, 64)
	copy(raw, []byte{'\x7f', 'E', 'L', 'F', 2, 1, 1})
	binary.LittleEndian.PutUint16(raw[16:], 3)
	binary.LittleEndian.PutUint16(raw[18:], 62)
	binary.LittleEndian.PutUint32(raw[20:], 1)
	binary.LittleEndian.PutUint16(raw[52:], 64)
	return raw
}

func encodedImage(t *testing.T, image *Image) []byte {
	t.Helper()
	var output bytes.Buffer
	if err := Write(&output, image); err != nil {
		testutil.FailErr(t, "Write failed", err)
	}
	return output.Bytes()
}

func TestOnefilePreservesOrderedFilesChecksumsAndLinks(t *testing.T) {
	image := &Image{Launcher: fixtureLauncher(), Members: []Member{
		{Name: "opengrep.bin", Executable: true, Data: []byte("native program")},
		{Name: "lib/data", Data: []byte{0, 1, 2}},
		{Name: "lib/alias", Link: "data"},
	}}
	raw := encodedImage(t, image)
	restored, err := Read(raw)
	if err != nil || !reflect.DeepEqual(restored, image) {
		t.Fatalf("restored payload=%+v error=%v", restored, err)
	}
	restored.Members[0].Data = []byte("relocated native program")
	changed := encodedImage(t, restored)
	reloaded, err := Read(changed)
	if err != nil || !reflect.DeepEqual(reloaded, restored) || bytes.Equal(raw, changed) {
		t.Fatalf("rewritten payload=%+v error=%v", reloaded, err)
	}
	if dataChecksum(nil) != 1 {
		t.Fatal("zero CRC was not mapped to the launcher's sentinel")
	}
}

func rawPayload(t *testing.T, plain []byte) []byte {
	t.Helper()
	var packed bytes.Buffer
	packed.Write(fixtureLauncher())
	packed.WriteString("KAY")
	writer, err := zstd.NewWriter(&packed, zstd.WithEncoderConcurrency(1))
	testutil.FailErr(t, "zstd.NewWriter failed", err)
	if _, err := writer.Write(plain); err != nil {
		testutil.FailErr(t, "writer.Write failed", err)
	}
	if err := writer.Close(); err != nil {
		testutil.FailErr(t, "writer.Close failed", err)
	}
	size := packed.Len() - 64
	if err := binary.Write(&packed, binary.LittleEndian, uint64(size)); err != nil {
		testutil.FailErr(t, "binary.Write failed", err)
	}
	return packed.Bytes()
}

func validMemberPayload(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString(name)
	buf.WriteByte(0)
	buf.WriteByte(0) // regular file flags
	testutil.FailErr(t, "write size", binary.Write(&buf, binary.LittleEndian, uint64(len(data))))
	testutil.FailErr(t, "write crc", binary.Write(&buf, binary.LittleEndian, dataChecksum(data)))
	buf.Write(data)
	buf.WriteByte(0) // end of members
	return rawPayload(t, buf.Bytes())
}

func TestOnefileRefusesAmbiguousOrCorruptPayloads(t *testing.T) {
	valid := encodedImage(t, &Image{Launcher: fixtureLauncher(), Members: []Member{{Name: "program", Data: []byte("body")}}})
	if _, err := Read(valid); err != nil {
		t.Fatalf("baseline valid image rejected: %v", err)
	}
	for name, tc := range map[string]struct {
		raw     []byte
		wantSub string
	}{
		"short":               {valid[:8], ""},
		"truncated trailer":   {valid[:len(valid)-1], ""},
		"unknown compression": {bytes.Replace(valid, []byte("KAY"), []byte("KAX"), 1), ""},
		"invalid ELF":         {append([]byte("bad!"), valid[4:]...), "bad magic number"},
		"unterminated name":   {rawPayload(t, []byte("missing terminator")), "name"},
		"path escape":         {validMemberPayload(t, "../outside", []byte("body")), "name"},
		"unknown flags":       {rawPayload(t, []byte("file\x00\xff")), "flag"},
		"link escape":         {rawPayload(t, []byte("file\x00\x02../outside\x00\x00")), "link"},
		"empty members":       {rawPayload(t, []byte{0}), ""},
		"long name":           {validMemberPayload(t, string(bytes.Repeat([]byte{'x'}, 1024)), []byte("body")), "exceeds its bound"},
		"wrong checksum":      {rawPayload(t, []byte("file\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x02\x00\x00\x00x\x00")), "checksum"},
		"expanded size":       {rawPayload(t, []byte("file\x00\x00\xff\xff\xff\xff\xff\xff\xff\xff\x01\x00\x00\x00")), "bound"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Read(tc.raw)
			if err == nil {
				t.Fatal("invalid attached payload was accepted")
			}
			if tc.wantSub != "" && !bytes.Contains([]byte(err.Error()), []byte(tc.wantSub)) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestOnefileWriterRefusesUnsafeMemberSets(t *testing.T) {
	for _, members := range [][]Member{nil, {{Name: "../outside"}}, {{Name: "same"}, {Name: "same"}}, {{Name: "link", Link: "/outside"}}, {{Name: "link", Link: "target", Data: []byte("ambiguous")}}} {
		var output bytes.Buffer
		if err := Write(&output, &Image{Launcher: fixtureLauncher(), Members: members}); err == nil {
			t.Fatal("unsafe output payload accepted")
		}
	}
}

func TestOnefileRejectsUnboundedOrOverlappingELFTables(t *testing.T) {
	for _, field := range []int{32, 40, 54, 56, 58, 60, 62} {
		raw := fixtureLauncher()
		if field == 32 || field == 54 {
			binary.LittleEndian.PutUint16(raw[56:], 1)
		}
		if field == 40 || field == 58 {
			binary.LittleEndian.PutUint16(raw[60:], 1)
		}
		binary.LittleEndian.PutUint16(raw[field:], 0xffff)
		if err := validateLauncher(raw); err == nil {
			t.Fatalf("unbounded ELF table field %d accepted", field)
		}
	}
}
