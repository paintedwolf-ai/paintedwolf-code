package hostsyntax

// Grammar names the language a value is encoded for.
type Grammar string

const (
	GrammarShell    Grammar = "shell"
	GrammarPython   Grammar = "python"
	GrammarToolCall Grammar = "tool_call"
	GrammarJSON     Grammar = "json"
)

// Encoded is text built by one of this package's encoders or shape builders.
// Only this package's types satisfy it, so holding an Encoded value proves
// the text came from hostsyntax.
type Encoded interface {
	String() string
	encoded()
}

// Value is executable text built by one of this package's grammar encoders.
type Value interface {
	Encoded
	Grammar() Grammar
}

func (Shell) Grammar() Grammar    { return GrammarShell }
func (Python) Grammar() Grammar   { return GrammarPython }
func (ToolCall) Grammar() Grammar { return GrammarToolCall }
func (JSON) Grammar() Grammar     { return GrammarJSON }

func (Shell) encoded()     {}
func (Python) encoded()    {}
func (ToolCall) encoded()  {}
func (CallShape) encoded() {}
func (JSON) encoded()      {}

// Encoded text crosses JSON and other text encodings as its string.
func (s Shell) MarshalText() ([]byte, error)    { return []byte(s.text), nil }
func (p Python) MarshalText() ([]byte, error)   { return []byte(p.text), nil }
func (c ToolCall) MarshalText() ([]byte, error) { return []byte(c.String()), nil }
func (j JSON) MarshalText() ([]byte, error)     { return []byte(j.text), nil }
