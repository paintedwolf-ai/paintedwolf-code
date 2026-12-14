package hitl

// ApprovalPayload is the one typed subject a tool approval carries beyond its
// action: local services, a direct IP, a declared destination set or an
// outbound secret. Its type is the declaration; the plan compiler refuses a
// type it does not know.
type ApprovalPayload interface{ approvalPayload() }

func (*SocketCapability) approvalPayload()   {}
func (*DirectIPCapability) approvalPayload() {}
func (*DeclaredEndpoints) approvalPayload()  {}
func (*SecretScreen) approvalPayload()       {}

// PayloadAs returns the payload as T, or T's zero value when the payload is
// another subject.
func PayloadAs[T ApprovalPayload](p ApprovalPayload) T {
	v, _ := p.(T)
	return v
}
