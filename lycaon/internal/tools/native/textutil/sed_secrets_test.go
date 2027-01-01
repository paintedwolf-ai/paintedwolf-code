package textutil

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/textutil/sedscript"
)

// uncompiled accepts every regex; the script is only read here.
type uncompiled struct{}

func (uncompiled) Compile(context.Context, string, bool, bool) (sedscript.Regex, error) {
	return uncompiled{}, nil
}
func (uncompiled) Find(context.Context, []byte, int) ([]int, error) { return nil, nil }
func (uncompiled) Groups() int                                      { return 9 }

// Sed may hold a secret only where its script writes it out whole, and nothing
// afterwards searches, cuts or keeps the line that has it.
func TestSedPlacesSecretsWhole(t *testing.T) {
	mark := commandprogram.NewSecretMarks().Mark(secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd"))
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 8 << 20, State: 1024})
	testutil.FailErr(t, "program memory", err)
	for script, places := range map[string]bool{
		"s|@@|SECRET|":                      true,
		"s/^k=.*/k=SECRET/g":                true,
		"2s,a,\\1SECRET&,2":                 true,
		"s|@A@|SECRET|; s|@B@|SECRET|":      true,
		"s|@A@|SECRET|\ns|__B__|plain|":     true,
		"/^#/d; s|@@|SECRET|p; 3q":          true,
		"/^KEY=/c\\KEY=SECRET":              true,
		"$a KEY=SECRET":                     true,
		"1i\\\nKEY=SECRET\n/^a/d":           true,
		"/^a/{s|@@|SECRET|;p}":              true,
		"s|@@|\\USECRET|":                   false,
		"s|@@|SECRET|w out":                 false,
		"s-@@-SECRET-":                      false,
		"s|@A@|SECRET|; s|a|b|":             false,
		"s|@A@|SECRET|; s|@.*@|b|":          false,
		"s|@A@|SECRET|; /a/d":               false,
		"s|@A@|SECRET|; /@A@/,/a/p":         false,
		"s|@A@|SECRET|; y/abc/xyz/":         false,
		"s|@A@|SECRET|; l":                  false,
		"s|@A@|SECRET|; h":                  false,
		"s|@A@|SECRET|; s|@B@|x|; s|e|x|; ": false,
		":a; s|@A@|SECRET|; ta":             false,
		"s|@A@|x|; # SECRET":                false,
	} {
		text := strings.ReplaceAll(script, "SECRET", mark)
		program, err := sedscript.Parse(t.Context(), memory, text, false, uncompiled{})
		testutil.FailErr(t, script, err)
		defer program.Close()
		placed, searched, ok := program.Places(commandprogram.CountSecretMarks, apartFromSecrets)
		if got := ok && searched == "" && placed == commandprogram.CountSecretMarks(text); got != places {
			t.Errorf("%q: placed %d, searched %q, ok %v, want it admitted: %v", script, placed, searched, ok, places)
		}
	}
}

// A sed that stores a secret in its file says so before it runs, and names the
// older writing tools whose denial covers it. A sed that prints does neither.
func TestSedSaysWhetherItStoresItsSecret(t *testing.T) {
	h := newHarness(t)
	for command, stores := range map[string]bool{
		"sed -i s/@@/SECRET/ app.env":        true,
		"sed -n -i $a,K=SECRET a.env b.env":  true,
		"sed -i s/^K=SECRET$/K=new/ app.env": true,
		"sed s/@@/SECRET/ app.env":           false,
		"sed -i s/@@/plain/ app.env":         false,
		"sed -i s/a*SECRET/plain/ app.env":   false,
		"sed -i s/@@/plain/ SECRET":          false,
	} {
		words := strings.Fields(strings.ReplaceAll(command, "SECRET", secretmatch.ReferenceToken("01234567-89ab-4cde-8f01-23456789abcd")))
		argv := make(commandprogram.Fields, len(words))
		for i, word := range words {
			argv[i] = commandprogram.Field{Value: strings.ReplaceAll(word, ",", " ")}
		}
		if got := h.owners.WritesReference(t.Context(), h.memory, argv); got != stores {
			t.Errorf("%s stores its secret: %t, want %t", command, got, stores)
		}
		mode, known := h.owners.SelectMode(t.Context(), h.memory, argv)
		if stores && (!known || mode != "-i") {
			t.Errorf("%s has mode %q, known %t, want -i", command, mode, known)
		}
	}
}
