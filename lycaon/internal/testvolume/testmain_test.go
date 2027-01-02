package testvolume

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	SweepStrays()
	code := m.Run()
	CloseShared()
	SweepStrays()
	os.Exit(code)
}
