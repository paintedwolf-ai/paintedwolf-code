package reviewdetails

import "github.com/lycaon/lycaon/internal/workflow/review/internal/reviewmint"

// ProducerSymbol is the sole authoritative producer symbol for review refusal details.
const ProducerSymbol = reviewmint.ProducerSymbol

// Details is the read-only sealed carrier of authoritative review refusal facts
// minted exclusively by internal/workflow/review.
type Details = reviewmint.Details
