package managedwrite

import (
	"strings"
	"testing"
)

// A printed sed result may hold a secret only where a replacement puts it
// whole, and nothing afterwards searches or cuts it.
func TestSedStreamPlacesSecretsWhole(t *testing.T) {
	const secret = "{{paintedwolf-secret:01234567-89ab-4cde-8f01-23456789abcd}}"
	for script, places := range map[string]bool{
		"s|@@|SECRET|":                      true,
		"s/^k=.*/k=SECRET/g":                true,
		"2s,a,\\1SECRET&,2":                 true,
		"s|@A@|SECRET|; s|@B@|SECRET|":      true,
		"s|@A@|SECRET|\ns|__B__|plain|":     true,
		"s|a|plain|":                        false,
		"s|SECRET|x|":                       false,
		"s|@@|\\USECRET|":                   false,
		"s|@@|SECRET|w out":                 false,
		"s-@@-SECRET-":                      false,
		"s|@A@|SECRET|; s|a|b|":             false,
		"s|@A@|SECRET|; s|@.*@|b|":          false,
		"s|@A@|SECRET|; y/abc/xyz/":         false,
		"s|@A@|SECRET|; s|@B@|x|; s|e|x|; ": false,
		"/SECRET/d":                         false,
	} {
		err := checkSedSubstitutions(strings.ReplaceAll(script, "SECRET", secret))
		if (err == nil) != places {
			t.Errorf("%q: %v, want it admitted: %v", script, err, places)
		}
	}
}
