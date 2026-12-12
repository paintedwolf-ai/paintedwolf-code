package definition

import "strings"

// OptionDeclared is the one option equality for workflow choice prompts:
// answer validation, reject matching and reject_options load validation all
// call it. Option identity ignores case and surrounding space.
func OptionDeclared(options []string, choice string) bool {
	choice = strings.TrimSpace(choice)
	for _, o := range options {
		if strings.EqualFold(strings.TrimSpace(o), choice) {
			return true
		}
	}
	return false
}

// RejectsAnswer is the one rule for a declined decision: exactly one choice,
// naming a declared reject option. The answer's words carry no meaning.
func (p UserFeedbackPrompt) RejectsAnswer(choices []string) bool {
	return len(choices) == 1 && OptionDeclared(p.RejectOptions, choices[0])
}
