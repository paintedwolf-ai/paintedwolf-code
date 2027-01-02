package secretmatch

// DerivedText is a text that a command makes from secrets without seeing
// them: Make builds it once the references in Source have their values.
type DerivedText struct {
	Source string
	Make   func(source string) (string, error)
}

// DerivedTexts finds the derived text that a reference id names. Such an id
// belongs to one running program and is no stored secret.
type DerivedTexts func(id string) (DerivedText, bool)
