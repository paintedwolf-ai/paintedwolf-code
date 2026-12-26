package failure

import "github.com/lycaon/lycaon/internal/httpclient"

// RedirectedMessage tells a person where a provider's address redirects to and
// what to change.
func RedirectedMessage(refused *httpclient.RedirectRefusedError) string {
	if refused.Address == "" {
		return "This address redirects to another address on the same server. Correct the provider's address in Settings."
	}
	return "This address redirects to " + refused.Address + ". If you trust that address, enter it as the provider's address in Settings."
}
