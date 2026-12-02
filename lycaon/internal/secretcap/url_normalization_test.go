package secretcap

import (
	"math/rand"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestReviewURLAcrossMalformedEscapes(t *testing.T) {
	rng := rand.New(rand.NewSource(2601))
	for _, value := range []string{"fixture", "per%cent", "plus space", "p@ss:w\"or\\d&é"} {
		var screen EchoScreen
		screen.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: value}}})
		ref := secretmatch.ReferenceToken(echoID)
		for range 96 {
			var encoded strings.Builder
			for _, b := range []byte(value) {
				if rng.Intn(2) == 0 || b == '%' || b > 127 {
					encoded.WriteByte('%')
					encoded.WriteString(strings.ToUpper(strconv.FormatUint(uint64(b), 16)))
				} else {
					encoded.WriteByte(b)
				}
			}
			for _, loc := range []string{"/canary?q=" + encoded.String() + "&z=%zz", "/canary?z=%zz&q=" + encoded.String(), "/%zz/" + encoded.String(), "/%zz?q=" + url.QueryEscape(value)} {
				safe, refs := screen.ReviewURL(loc)
				if !slices.Equal(refs, []string{ref}) || !strings.Contains(safe, ref) || !strings.Contains(safe, "%zz") {
					t.Fatal("invalid neighboring escape hid a binding or changed unrelated text")
				}
			}
		}
	}
}

func TestReviewURLNamesLiteralAndFormBindings(t *testing.T) {
	var screen EchoScreen
	screen.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: "synthetic+pair"}, punctID: {value: "synthetic pair"}}})
	_, refs := screen.ReviewURL("/example?bad=%zz&q=synthetic+pair")
	if len(refs) != 2 || !slices.Contains(refs, secretmatch.ReferenceToken(echoID)) || !slices.Contains(refs, secretmatch.ReferenceToken(punctID)) {
		t.Fatal("the URL must attribute both interpretations of a plus sign")
	}
}
