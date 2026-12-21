package hoststate

import "github.com/lycaon/lycaon/internal/workerrecords"

// MessageBodySizeBand classifies a worker message body relative to
// workerrecords.MaxMessageBodyBytes.
type MessageBodySizeBand string

const (
	MessageBodyBelowLimit MessageBodySizeBand = "below_limit"
	MessageBodyAtLimit    MessageBodySizeBand = "at_limit"
	MessageBodyAboveLimit MessageBodySizeBand = "above_limit"
)

// MessageBodySizeSpec pairs a body-size band with its representative byte count
// and whether it exceeds workerrecords.MaxMessageBodyBytes.
type MessageBodySizeSpec struct {
	Band      MessageBodySizeBand
	Bytes     int
	OverLimit bool
}

// MessageBodySizeBands enumerates the closed body-size axis derived from
// workerrecords.MaxMessageBodyBytes.
func MessageBodySizeBands() []MessageBodySizeSpec {
	return []MessageBodySizeSpec{
		{Band: MessageBodyBelowLimit, Bytes: workerrecords.MaxMessageBodyBytes - 1, OverLimit: false},
		{Band: MessageBodyAtLimit, Bytes: workerrecords.MaxMessageBodyBytes, OverLimit: false},
		{Band: MessageBodyAboveLimit, Bytes: workerrecords.MaxMessageBodyBytes + 1, OverLimit: true},
	}
}

// MessageSendToolSpec identifies a worker-message send tool, the role that
// invokes it, and its body argument name.
type MessageSendToolSpec struct {
	Tool  string
	Role  string
	Field string
}

// MessageSendTools enumerates the send tools subject to the message body limit.
func MessageSendTools() []MessageSendToolSpec {
	return []MessageSendToolSpec{
		{Tool: "instruct_worker", Role: "coordinator", Field: "instructions"},
		{Tool: "message_coordinator", Role: "worker", Field: "text"},
	}
}
