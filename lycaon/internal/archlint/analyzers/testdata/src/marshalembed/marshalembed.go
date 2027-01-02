package marshalembed

import "encoding/json"

type wire struct {
	Items []string `json:"items"`
}

func (w wire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Items) }

type plain struct {
	Name string `json:"name"`
}

type extended struct {
	wire       // want `extended embeds wire, whose MarshalJSON hides extended's JSON fields`
	Extra bool `json:"extra"`
}

type pointer struct {
	*wire      // want `pointer embeds \*wire, whose MarshalJSON hides pointer's JSON fields`
	Extra bool `json:"extra"`
}

// A struct that declares its own MarshalJSON decides its encoding.
type decided struct {
	wire
	Extra bool `json:"extra"`
}

func (d decided) MarshalJSON() ([]byte, error) { return json.Marshal(d.Extra) }

// Without JSON fields of its own, the struct has nothing to lose.
type composed struct {
	wire
	count int
}

// A json:"-" tag does not stop Go from promoting MarshalJSON.
type skipped struct {
	wire  `json:"-"` // want `skipped embeds wire, whose MarshalJSON hides skipped's JSON fields`
	Extra bool       `json:"extra"`
}

type otherWire struct {
	Values []string `json:"values"`
}

func (w otherWire) MarshalJSON() ([]byte, error) { return json.Marshal(w.Values) }

// Two promoted MarshalJSON methods at the same depth cancel out, so encoding/json
// encodes the struct's own fields normally.
type canceled struct {
	wire
	otherWire
	Extra bool `json:"extra"`
}

type promoted struct {
	plain
	Extra bool `json:"extra"`
}

func use() any {
	return []any{
		extended{}, pointer{}, decided{}, composed{count: 1}, skipped{}, canceled{}, promoted{},
		struct {
			wire       // want `struct embeds wire, whose MarshalJSON hides struct's JSON fields`
			Extra bool `json:"extra"`
		}{},
	}
}
