package secretcap

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

const (
	echoID    = "22222222-2222-4222-8222-222222222222"
	punctID   = "11111111-1111-4111-8111-111111111111"
	plainEcho = "s3cretValue99"
	punctEcho = "p@ss:w\"or\\d&é"
)

func echoFixture() (*Resolution, *EchoScreen) {
	r := &Resolution{values: map[string]resolvedValue{echoID: {value: plainEcho}, punctID: {value: punctEcho}}}
	s := new(EchoScreen)
	s.Add(r)
	return r, s
}

func readEcho(t testing.TB, s *EchoScreen, source io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(s.Reader(source))
	if err != nil {
		t.Fatalf("read screened body: %v", err)
	}
	return string(b)
}

func TestEchoScreenCorpus(t *testing.T) {
	r, s := echoFixture()
	ref, punct := secretmatch.ReferenceToken(echoID), secretmatch.ReferenceToken(punctID)
	b64 := func(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
	type row struct {
		name, body, want string
		embedded         bool
	}
	rows := []row{
		{"none", "data: line-0\n\ndata: line-1\n\n", "data: line-0\n\ndata: line-1\n\n", false},
		{"words", "authentication authorization configuration", "authentication authorization configuration", false},
		{"json", `{"echo":"` + plainEcho + `","n":1}`, `{"echo":"` + ref + `","n":1}`, false},
		{"punct", "password=" + punctEcho + "\n", "password=" + punct + "\n", false},
		{"adjacent", plainEcho + plainEcho, ref + ref, false},
		{"prefix", plainEcho + plainEcho[:5], ref + plainEcho[:5], false},
		{"base64", `{"b":"` + b64(plainEcho) + `"}`, `{"b":"` + ref + `"}`, false},
		{"glued", `\n` + b64(punctEcho), `\n` + punct, false},
		{"align0", "Authorization: Basic " + b64("adm:"+plainEcho) + "\n", "Authorization: Basic YWRt***\n", true},
		{"align1", "Authorization: Basic " + b64("admi:"+plainEcho) + "\n", "Authorization: Basic YWRt***\n", true},
		{"align2", "Authorization: Basic " + b64("admin:"+plainEcho) + "\n", "Authorization: Basic YWRtaW46" + ref + "\n", true},
		{"basic_punct", "Authorization: Basic " + b64("admin:"+punctEcho) + "\n", "Authorization: Basic YWRtaW46" + punct + "\n", true},
		{"url", "t=" + base64.RawURLEncoding.EncodeToString([]byte("admin:"+punctEcho+"??>>")) + "&x=1", "t=YWRtaW46" + punct + "_Pz4-&x=1", true},
		{"padded_end", b64("a:"+plainEcho) + " tail", "*** tail", true},
		{"raw_end", base64.RawStdEncoding.EncodeToString([]byte("ab:"+punctEcho)) + "\"", "YWI6" + punct + "\"", true},
		{"two", punctEcho + " and " + b64("u:"+plainEcho), punct + " and ***", true},
	}
	for i, form := range secretmatch.EncodedForms(punctEcho) {
		rows = append(rows, row{fmt.Sprintf("form_%d", i), "x=" + form + ";", "x=" + punct + ";", false})
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if !row.embedded && row.want != r.ReferenceEchoes(row.body) {
				t.Fatal("buffered oracle differed")
			}
			check := func(parts ...io.Reader) {
				got := readEcho(t, s, io.MultiReader(parts...))
				if got != row.want {
					t.Fatal("output differed from corpus")
				}
			}
			for i := 0; i <= len(row.body); i++ {
				check(strings.NewReader(row.body[:i]), strings.NewReader(row.body[i:]))
			}
			rng := rand.New(rand.NewSource(1))
			for range 200 {
				var parts []io.Reader
				for rest := row.body; rest != ""; {
					n := 1 + rng.Intn(min(7, len(rest)))
					parts = append(parts, strings.NewReader(rest[:n]))
					rest = rest[n:]
				}
				check(parts...)
			}
		})
	}
}

func TestEchoScreenHold(t *testing.T) {
	_, s := echoFixture()
	var source bytes.Buffer
	reader := s.Reader(&source).(*echoReader)
	for _, step := range []struct{ input, output, held string }{
		{"data: line-0\n\n", "data: line-0\n\n", ""},
		{"Hello wor", "Hello ", "wor"},
		{"ld and " + plainEcho[:6], "world and ", plainEcho[:6]},
		{plainEcho[6:] + "\n", secretmatch.ReferenceToken(echoID) + "\n", ""},
	} {
		source.WriteString(step.input)
		var dst [128]byte
		n, err := reader.Read(dst[:])
		if err != nil || string(dst[:n]) != step.output || string(reader.buf[reader.at:]) != step.held {
			t.Fatal("release or retained prefix differs")
		}
	}
}

func TestEchoScreenTerminal(t *testing.T) {
	_, s := echoFixture()
	long := plainEcho + "-and-more"
	s.Add(&Resolution{values: map[string]resolvedValue{punctID: {value: long}}})
	failed := errors.New("transfer interrupted")
	for _, row := range []struct{ body, want string }{{plainEcho, secretmatch.ReferenceToken(echoID)}, {long[:18], secretmatch.ReferenceToken(echoID) + "-and-"}, {plainEcho[:6], plainEcho[:6]}, {long, secretmatch.ReferenceToken(punctID)}} {
		for _, end := range []error{io.EOF, failed} {
			src := io.MultiReader(strings.NewReader(row.body), iotest.ErrReader(end))
			got, err := io.ReadAll(s.Reader(src))
			if string(got) != row.want || (errors.Is(end, io.EOF) && err != nil) || (!errors.Is(end, io.EOF) && !errors.Is(err, end)) {
				t.Fatal("terminal match or error differs")
			}
		}
	}
}

func TestEchoScreenGrowth(t *testing.T) {
	var s EchoScreen
	r, _ := echoFixture()
	reader := s.Reader(strings.NewReader(plainEcho + "\n" + plainEcho))
	first := make([]byte, len(plainEcho)+1)
	if _, err := io.ReadFull(reader, first); err != nil || string(first) != plainEcho+"\n" {
		t.Fatal("pre-resolution body differed")
	}
	s.Add(r)
	second, err := io.ReadAll(reader)
	if err != nil || string(second) != secretmatch.ReferenceToken(echoID) {
		t.Fatal("new resolution did not screen remaining body")
	}
}
