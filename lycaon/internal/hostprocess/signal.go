package hostprocess

import "fmt"

// signalKind is the accepted operation, independent of native signal numbers.
type signalKind uint8

const (
	signalTerminate signalKind = iota + 1
	signalKill
	signalInterrupt
	signalHangup
	signalStop
	signalContinue
	signalUser1
	signalUser2
)

var signalNames = map[ProcessSignalName]signalKind{
	signalNameTERM: signalTerminate, signalNameKILL: signalKill, signalNameINT: signalInterrupt,
	signalNameHUP: signalHangup, signalNameSTOP: signalStop, signalNameCONT: signalContinue,
	signalNameUSR1: signalUser1, signalNameUSR2: signalUser2,
}

func parseSignal(name string) (signalKind, error) {
	if kind, ok := signalNames[ProcessSignalName(name)]; ok {
		return kind, nil
	}
	return 0, fmt.Errorf("unsupported signal %q", name)
}
