package evidence

import (
	"net/url"
	"strings"
)

// ShownRecord is one record row whose text a result shows whole and unchanged.
type ShownRecord struct {
	Relation string
	// Identity holds the values of the relation's identity columns.
	Identity []string
	Text     string
}

// NewShownRecord reads the row that a record source pin names.
func NewShownRecord(relation, identity string, text []byte) (ShownRecord, error) {
	shown := ShownRecord{Relation: relation, Text: string(text)}
	for part := range strings.SplitSeq(identity, "/") {
		value, err := url.PathUnescape(part)
		if err != nil {
			return ShownRecord{}, err
		}
		shown.Identity = append(shown.Identity, value)
	}
	return shown, nil
}
