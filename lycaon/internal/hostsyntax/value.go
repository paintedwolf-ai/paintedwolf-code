package hostsyntax

// Grammar names the language a value is encoded for.
type Grammar string

const (
	GrammarShell    Grammar = "shell"
	GrammarPython   Grammar = "python"
	GrammarToolCall Grammar = "tool_call"
	GrammarJSON     Grammar = "json"
)

// Value is text built by one of this package's encoders. Only this package's
// types satisfy it, so holding a Value proves the text came from an encoder.
type Value interface {
	String() string
	Grammar() Grammar
	encoded()
}

func (Shell) Grammar() Grammar    { return GrammarShell }
func (Python) Grammar() Grammar   { return GrammarPython }
func (ToolCall) Grammar() Grammar { return GrammarToolCall }
func (JSON) Grammar() Grammar     { return GrammarJSON }

func (Shell) encoded()    {}
func (Python) encoded()   {}
func (ToolCall) encoded() {}
func (JSON) encoded()     {}

// Encoded text crosses JSON and other text encodings as its string.
func (s Shell) MarshalText() ([]byte, error)    { return []byte(s.text), nil }
func (p Python) MarshalText() ([]byte, error)   { return []byte(p.text), nil }
func (c ToolCall) MarshalText() ([]byte, error) { return []byte(c.text), nil }
func (j JSON) MarshalText() ([]byte, error)     { return []byte(j.text), nil }

// IsZero reports whether a value holds no text, the form a fact takes when
// the call it names is unavailable.
func IsZero(v Value) bool { return v == nil || v.String() == "" }
