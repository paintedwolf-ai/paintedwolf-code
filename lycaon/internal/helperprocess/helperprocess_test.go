package helperprocess

import "testing"

func TestEntryIsExactlyTheDeclaredFirstArguments(t *testing.T) {
	for _, entry := range entries {
		if !Entry([]string{"bin", entry, "x"}) {
			t.Fatalf("%s does not start a helper", entry)
		}
		if Entry([]string{entry}) || Entry([]string{"bin", "x", entry}) {
			t.Fatalf("%s outside the first argument started a helper", entry)
		}
	}
	if Entry([]string{"bin", "serve"}) {
		t.Fatal("an engine command started a helper")
	}
}
