package transcript

import "github.com/lycaon/lycaon/pkg/api"

// StampUserVisibility marks host kicks and loop wake prompts internal at persist time.
func StampUserVisibility(msg *api.Message) {
	if msg == nil || msg.Role != api.MessageRoleUser {
		return
	}
	if msg.Visibility != "" {
		return
	}
	if msg.Origin == api.MessageOriginHost {
		msg.Visibility = api.MessageVisibilityInternal
	}
}
