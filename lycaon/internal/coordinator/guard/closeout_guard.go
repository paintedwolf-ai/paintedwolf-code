package guard

const (
	CoordinatorCloseoutNoAnswerCode = "COORDINATOR_CLOSEOUT_NO_ANSWER"
	// OverlayDispositionRequiredCode blocks closeout while a delivered change
	// awaits promote, reject or shelve.
	OverlayDispositionRequiredCode = "OVERLAY_DISPOSITION_REQUIRED_BEFORE_CLOSEOUT"
	// ProgressOpenBeforeCloseoutCode blocks closeout while plan rows are open.
	ProgressOpenBeforeCloseoutCode = "PROGRESS_OPEN_BEFORE_CLOSEOUT"
)
