package guidance

// StatedListKey is the feedback detail that holds a ListStatement.
const StatedListKey = "stated_list"

// UnknownListTotal is the total of a list whose producer stopped counting.
const UnknownListTotal = -1

// ListStatement is the producer's word on the list a warning names: the detail
// that holds the items, how many there were, and whether all of them are held.
type ListStatement struct {
	Field    string `json:"field"`
	Total    int    `json:"total,omitempty"`
	Complete bool   `json:"complete"`
}

// StatedItems is a list read back with its statement. The zero value is a list
// nobody vouched for, so it is not complete.
type StatedItems struct {
	Items    []string
	Total    int
	Complete bool
}

// known is the count the list can vouch for.
func (l StatedItems) known() int { return max(l.Total, len(l.Items)) }

// StateList stores items under field together with how much of the list they are.
func StateList(details map[string]any, field string, items []string, total int) {
	details[field] = items
	statement := ListStatement{Field: field, Total: max(total, 0), Complete: total == len(items)}
	details[StatedListKey] = statement
}

// StatedList reads the list a producer stated in details.
func StatedList(details map[string]any) StatedItems {
	statement, ok := details[StatedListKey].(ListStatement)
	if !ok {
		return StatedItems{}
	}
	items, _ := details[statement.Field].([]string)
	return StatedItems{Items: items, Total: statement.Total, Complete: statement.Complete && len(items) == statement.Total}
}
