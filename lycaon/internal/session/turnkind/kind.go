// Package turnkind declares turn ownership and its journal payload.
package turnkind

type Kind string

const (
	User       Kind = "user"
	Recovery   Kind = "recovery"
	HostSignal Kind = "host_signal"
)

type Fact struct {
	Kind             Kind
	Recovery         bool
	HostSignal       bool
	WorkerAssignment bool
}

// Facts binds each owner to one payload shape and its assignment capability.
func Facts() []Fact {
	return []Fact{
		{Kind: User, WorkerAssignment: true},
		{Kind: Recovery, Recovery: true},
		{Kind: HostSignal, HostSignal: true},
	}
}
