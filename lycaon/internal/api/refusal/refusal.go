// Package refusal has one type per notice an HTTP handler refuses a request
// with. Its fields are the facts the notice declares.
package refusal

import wire "github.com/lycaon/lycaon/pkg/api"

// Refusal is one refused request: what happened and the facts it concerns.
type Refusal interface {
	Code() wire.ApiErrorCode
	// Facts are the notice's template variables and the response's details.
	// An empty optional fact is absent.
	Facts() map[string]any
}
