//go:build !darwin

package nativegen

import "time"

func recordCrashIncident(string, int, string, string, time.Time) {}
