package toolsecrets

import (
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// ReferenceEchoesInError rewrites resolved values a failing consumer echoed
// into its reject data or error text.
func ReferenceEchoesInError(secrets *secretcap.Resolution, err error) error {
	if err == nil {
		return nil
	}
	if reject, amended := toolrejection.Amend(err); reject != nil {
		for name, value := range reject.Data {
			reject.Data[name] = secrets.ReferenceEchoesIn(value)
		}
		return amended
	}
	if text := secrets.ReferenceEchoes(err.Error()); text != err.Error() {
		return echoRewrittenError{text: text, err: err}
	}
	return err
}

// echoRewrittenError keeps the cause for classification while its text carries references.
type echoRewrittenError struct {
	text string
	err  error
}

func (e echoRewrittenError) Error() string { return e.text }

func (e echoRewrittenError) Unwrap() error { return e.err }
