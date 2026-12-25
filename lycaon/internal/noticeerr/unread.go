package noticeerr

import wire "github.com/lycaon/lycaon/pkg/api"

// UnreadError reports a fact that could not be read. What the fact decides is
// held, neither allowed nor failed.
type UnreadError struct {
	Fact string
	// Notice tells a person what is held; empty leaves that to the caller.
	Notice wire.NoticeCode
	Cause  error
}

func (e *UnreadError) Error() string               { return "read " + e.Fact + ": " + e.Cause.Error() }
func (e *UnreadError) Unwrap() error               { return e.Cause }
func (e *UnreadError) NoticeCode() wire.NoticeCode { return e.Notice }
