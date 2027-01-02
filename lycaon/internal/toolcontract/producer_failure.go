package toolcontract

// ProducerFailure carries the domain's known effect and recovery evidence
// through an error boundary. Consumers retain it instead of assuming no effect.
type ProducerFailure interface {
	error
	ProducerResult() ProducerResult
}

const AcceptedUnpublishedWrite = "accepted_unpublished_write"

// OutputWithheld records staged bytes discarded before destination publication.
const OutputWithheld = "output_withheld"

// JudgedPipeline is the evidence of a check in a pipeline: the execution of
// the pipeline whose earlier stages decided its status.
const JudgedPipeline = "judged_pipeline"

// RedirectOpenFailed is the evidence of a command that did not run because one
// of its redirections failed to open; EvidenceRef names that redirect execution.
const RedirectOpenFailed = "redirect_open_failed"
