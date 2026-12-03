package secretcap

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

func TestRedirectReferencesIncludeAllMatchingBindings(t *testing.T) {
	screen := new(EchoScreen)
	screen.Add(&Resolution{values: map[string]resolvedValue{echoID: {value: plainEcho}, punctID: {value: plainEcho}}})
	want := []string{secretmatch.ReferenceToken(punctID), secretmatch.ReferenceToken(echoID)}
	for _, value := range []string{plainEcho, base64.StdEncoding.EncodeToString([]byte(plainEcho)), base64.StdEncoding.EncodeToString([]byte("prefix:" + plainEcho)), "%73" + plainEcho[1:]} {
		safe, refs := screen.ReviewURL("https://example.test/path?form=" + value)
		if strings.Contains(safe, value) || !slices.Equal(refs, want) {
			t.Fatal("the refused location did not retain exactly its matched references")
		}
	}
}
