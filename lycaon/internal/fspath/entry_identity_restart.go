package fspath

import "strings"

const (
	// handleMark begins a Linux file handle, which holds the inode generation.
	handleMark = "h"
	// volumeMark begins a volume that never gives a file number twice.
	volumeMark = "v"
)

// recordedEntry is an identity without its device, whose number a reboot or
// remount may change.
type recordedEntry struct {
	number string
	// creation tells the entry from others that had the number: a file handle,
	// a volume that keeps numbers, or a birth time.
	creation string
}

func parseRecordedEntry(identity string) recordedEntry {
	parts := strings.Split(identity, ":")
	if len(parts) < 2 {
		return recordedEntry{}
	}
	// Windows encodes vol:idxHigh:idxLow:ctHigh:ctLow (five numeric fields).
	if len(parts) == 5 && !strings.HasPrefix(parts[2], handleMark) && parts[2] != volumeMark {
		number := parts[1] + ":" + parts[2]
		creation := parts[3] + ":" + parts[4]
		if creation == "0:0" {
			creation = ""
		}
		return recordedEntry{number: number, creation: creation}
	}
	number := parts[1]
	creation := strings.Join(parts[2:], ":")
	if creation == "0:0" {
		creation = ""
	}
	return recordedEntry{number: number, creation: creation}
}

func (e recordedEntry) onVolume() bool { return strings.HasPrefix(e.creation, volumeMark+":") }

func (e recordedEntry) fromBirthTime() bool {
	return e.creation != "" && !e.onVolume() && !strings.HasPrefix(e.creation, handleMark)
}

// SameEntryAcrossRestart compares a recorded identity with a live one, ignoring
// the device. Compare two live entries with os.SameFile instead.
func SameEntryAcrossRestart(recorded, current string) bool {
	was, is := parseRecordedEntry(recorded), parseRecordedEntry(current)
	if was.number == "" || was.number != is.number {
		return false
	}
	// Releases up to 1.0.2 recorded the birth time on volumes that keep numbers.
	return was.creation == is.creation || was.fromBirthTime() && is.onVolume()
}

// HasCreationDiscriminator reports whether identity tells an entry from a later
// one with the same device and number.
func HasCreationDiscriminator(identity string) bool {
	return parseRecordedEntry(identity).creation != ""
}

// SameIncarnation is SameEntryAcrossRestart for identities that also prove that
// no later entry took over the number. Bare device and number never match.
func SameIncarnation(recorded, current string) bool {
	return HasCreationDiscriminator(recorded) && HasCreationDiscriminator(current) && SameEntryAcrossRestart(recorded, current)
}
