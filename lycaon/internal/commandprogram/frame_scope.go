package commandprogram

// frameScope is the variable view expansion reads in one frame: the call's
// NAME=value prefixes over the frame state's variables, its $0 and positional
// parameters, and the statuses it last settled. Assignments through it reach
// the shared state's variables, never the prefixes. A substitution reached
// during expansion runs in the frame the view was taken from.
type frameScope struct{ frame *frame }

var _ ExpansionScope = frameScope{}

func (f *frame) scope() frameScope {
	return frameScope{frame: f}
}

func (s frameScope) takes(origins ContentOrigins) { s.frame.state.vars.takes(origins) }

// reads notes where the content of a variable the statement expands came from.
func (s frameScope) reads(name string) {
	vars := s.frame.state.vars
	if _, ok := s.frame.prefix[name]; ok {
		vars.takes(s.frame.given)
		return
	}
	if origins := vars.values[name].origins; origins.Held {
		vars.takes(origins)
	}
}

func (s frameScope) Variable(name string) (string, bool) {
	s.reads(name)
	if value, ok := s.frame.prefix[name]; ok {
		return value.value, true
	}
	return s.frame.state.vars.Variable(name)
}

func (s frameScope) VariableElement(name string, index int64) (string, bool) {
	s.reads(name)
	if value, ok := s.frame.prefix[name]; ok {
		if index == 0 {
			return value.value, true
		}
		return "", false
	}
	return s.frame.state.vars.VariableElement(name, index)
}

func (s frameScope) VariableElements(name string) ([]string, bool) {
	s.reads(name)
	if value, ok := s.frame.prefix[name]; ok {
		return []string{value.value}, true
	}
	return s.frame.state.vars.VariableElements(name)
}

func (s frameScope) VariableElementKeys(name string) []int64 {
	if _, ok := s.frame.prefix[name]; ok {
		return nil
	}
	return s.frame.state.vars.VariableElementKeys(name)
}

func (s frameScope) MissingFolder(name string, index int64) string {
	if entry, ok := s.frame.prefix[name]; ok {
		if index == 0 {
			return entry.missingFolder
		}
		return ""
	}
	return s.frame.state.vars.MissingFolder(name, index)
}

func (s frameScope) ElementFolders(name string) []string {
	if entry, ok := s.frame.prefix[name]; ok {
		return []string{entry.missingFolder}
	}
	return s.frame.state.vars.ElementFolders(name)
}

// StatedText marks the references in text written in the submitted command. A
// sourced file's own text is text that the program reads.
func (s frameScope) StatedText(text string) string {
	if s.frame.parent.SourceUnitID != s.frame.e.ports.Invocation.SourceUnitID {
		return text
	}
	return s.frame.e.ports.SecretMarks.Mark(text)
}

func (s frameScope) Positional() []string {
	s.frame.state.vars.takes(s.frame.given)
	return s.frame.positional
}

func (s frameScope) ProgramName() string { return s.frame.unit }
func (s frameScope) Nounset() bool       { return s.frame.state.options.nounset }
func (s frameScope) LastStatus() int     { return s.frame.state.control.Status() }
func (s frameScope) PipeStatus() []int {
	if len(s.frame.state.pipeStatus) > 0 {
		return s.frame.state.pipeStatus
	}
	if s.frame.state.hasSinglePipe {
		return []int{s.frame.state.singlePipeStatus}
	}
	return []int{s.frame.state.control.Status()}
}
func (s frameScope) LastBackground() (string, bool) {
	return s.frame.state.lastJob, s.frame.state.hasJob
}
