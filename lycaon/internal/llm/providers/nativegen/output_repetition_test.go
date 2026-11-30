package nativegen

import "testing"

func TestVisibleProseRepetitionRequiresSustainedCyclesOutsideSource(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, suffix string
		want                 bool
	}{
		{name: "prose", want: true},
		{name: "fenced source", prefix: "````text\n```\n", suffix: "\n````\n"},
		{name: "prose after closed source", prefix: "~~~text\nprevious code\n~~~\n", want: true},
		{name: "indented source", prefix: "    "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var guard proseRepetition
			token := uint32(400)
			guard.repeated(&token, tc.prefix)
			words := []string{"This", " source", " contains", " no", " files.", " "}
			if tc.name == "indented source" {
				words[len(words)-1] = "\n    "
			}
			seen := false
			for i := 0; i < repetitionWindow+32; i++ {
				token := uint32(i%len(words) + 200)
				if guard.repeated(&token, words[i%len(words)]) {
					seen = true
					break
				}
			}
			if seen != tc.want {
				t.Errorf("repetition = %v, want %v", seen, tc.want)
			}
			guard.repeated(&token, tc.suffix)
		})
	}
}
