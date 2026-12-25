package evidence

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
)

// ScreenProgramText applies screen to every text of several lines in the stored
// outcome of a program and returns any other body as it is. The outcome is JSON,
// so its line breaks are escaped and a screen of the whole body would miss them.
func ScreenProgramText(stored string, screen func(string) string) string {
	_, content, ok := parseProgramObservation(stored)
	if !ok {
		return stored
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(content)
	before, after, found := strings.Cut(stored, body)
	if !ok || !found {
		return stored
	}
	return before + screenJSONTexts(body, screen) + after
}

// screenJSONTexts rewrites the strings of several lines in valid JSON and keeps
// every other byte.
func screenJSONTexts(body string, screen func(string) string) string {
	var out strings.Builder
	for body != "" {
		start := strings.IndexByte(body, '"')
		if start < 0 {
			break
		}
		end := start + 1
		for body[end] != '"' {
			if body[end] == '\\' {
				end++
			}
			end++
		}
		end++
		out.WriteString(body[:start])
		out.WriteString(screenJSONText(body[start:end], screen))
		body = body[end:]
	}
	return out.String() + body
}

func screenJSONText(literal string, screen func(string) string) string {
	var text string
	if err := json.Unmarshal([]byte(literal), &text); err != nil || !strings.Contains(text, "\n") {
		return literal
	}
	screened := screen(text)
	if screened == text {
		return literal
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(screened); err != nil {
		return literal
	}
	return strings.TrimSuffix(encoded.String(), "\n")
}
