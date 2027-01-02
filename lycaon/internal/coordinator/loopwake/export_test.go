package loopwake

// WaitTriggers lists everything that a wait can end on.
func WaitTriggers() []WaitTrigger {
	return []WaitTrigger{
		WaitTriggerTimer, WaitTriggerNextWorkerDone, WaitTriggerAllWorkersIdle, WaitTriggerOverlayPromote, WaitTriggerScanDone,
		WaitTriggerProcessDone, WaitTriggerWatchMatch, WaitTriggerHTTPReady, WaitTriggerPortReady, WaitTriggerProgramDone,
	}
}
