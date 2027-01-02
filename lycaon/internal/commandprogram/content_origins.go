package commandprogram

import (
	"io"
	"slices"
)

// ContentOrigins is where content from outside the workspace came from. Held
// without an address is content from outside that names none.
type ContentOrigins struct {
	Held bool
	URLs []string
}

// Add joins other into o.
func (o *ContentOrigins) Add(other ContentOrigins) {
	o.Held = o.Held || other.Held || len(other.URLs) > 0
	for _, address := range other.URLs {
		if address != "" && !slices.Contains(o.URLs, address) {
			o.URLs = append(o.URLs, address)
		}
	}
}

func (o ContentOrigins) and(other ContentOrigins) ContentOrigins {
	o.URLs = slices.Clone(o.URLs)
	o.Add(other)
	return o
}

// streamOrigins is where the content came from that a stream has delivered.
func streamOrigins(stream any) ContentOrigins {
	if from, ok := stream.(interface{ Origins() (bool, []string) }); ok {
		held, addresses := from.Origins()
		return ContentOrigins{Held: held, URLs: addresses}
	}
	return ContentOrigins{}
}

// addStreamOrigins tells a stream where the content comes from that is written
// into it.
func addStreamOrigins(stream any, held bool, addresses []string) {
	if to, ok := stream.(interface{ AddOrigins(bool, []string) }); ok {
		to.AddOrigins(held, addresses)
	}
}

// originInput is text that the shell feeds to a command.
type originInput struct {
	io.Reader
	origins ContentOrigins
}

func (i originInput) Origins() (bool, []string) { return i.origins.Held, i.origins.URLs }

// takes notes content from outside that the statement being run has expanded
// or read. What the statement starts or assigns may hold it.
func (v *Variables) takes(origins ContentOrigins) {
	if origins.Held {
		v.taken = v.taken.and(origins)
	}
}

// exportedOrigins is where the content of the exported variables came from.
func (v *Variables) exportedOrigins() ContentOrigins {
	var origins ContentOrigins
	for _, entry := range v.values {
		if entry.exported {
			origins.Add(entry.origins)
		}
	}
	return origins
}
