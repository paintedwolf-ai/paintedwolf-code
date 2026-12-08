package definition

import "strings"

// OptionDeclared reports whether choice names one of the declared options.
// Option identity ignores case and surrounding space.
func OptionDeclared(options []string, choice string) bool {
	choice = strings.TrimSpace(choice)
	for _, o := range options {
		if strings.EqualFold(strings.TrimSpace(o), choice) {
			return true
		}
	}
	return false
}

// RejectsAnswer reports whether an answer of the given choices declines the
// phase: exactly one choice, naming a declared reject option.
func (p UserFeedbackPrompt) RejectsAnswer(choices []string) bool {
	return len(choices) == 1 && OptionDeclared(p.RejectOptions, choices[0])
}
