package packboard

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ReservationsFromSnapshot returns active handoff reservations embedded in a board snapshot.
func ReservationsFromSnapshot(snap api.BoardSnapshot) []api.BoardReservationEntry {
	if snap.Workers == nil {
		return nil
	}
	raw, _ := (*snap.Workers)["active_reservations"].([]api.BoardReservationEntry)
	return raw
}

// ReservationsUnread reports that the board could not read which paths are held.
func ReservationsUnread(snap api.BoardSnapshot) bool {
	if snap.Workers == nil {
		return false
	}
	unread, _ := (*snap.Workers)["reservations_unread"].(bool)
	return unread
}

// EnrichSnapshotReservations attaches active path reservations for pack_board
// orientation, or that they could not be read.
func EnrichSnapshotReservations(snap *api.BoardSnapshot, rows []api.BoardReservationEntry, unread bool) {
	if snap == nil || len(rows) == 0 && !unread && snap.Workers == nil {
		return
	}
	if snap.Workers == nil {
		snap.Workers = &api.BoardWorkersSlice{}
	}
	delete(*snap.Workers, "active_reservations")
	delete(*snap.Workers, "reservations_unread")
	if unread {
		(*snap.Workers)["reservations_unread"] = true
	} else if len(rows) > 0 {
		(*snap.Workers)["active_reservations"] = append([]api.BoardReservationEntry(nil), rows...)
	}
}

// FormatReservedPathsLines renders active handoff reservations for coordinator peer digest.
func FormatReservedPathsLines(reservations []api.BoardReservationEntry) []string {
	if len(reservations) == 0 {
		return nil
	}
	lines := make([]string, 0, len(reservations)+1)
	lines = append(lines, "Reserved paths (active):")
	for _, r := range reservations {
		path := strings.TrimSpace(r.Path)
		job := strings.TrimSpace(r.JobID)
		if path == "" || job == "" {
			continue
		}
		if label := strings.TrimSpace(r.LegLabel); label != "" {
			lines = append(lines, fmt.Sprintf("- %s (%s)", path, label))
		} else {
			lines = append(lines, "- "+path)
		}
	}
	if len(lines) <= 1 {
		return nil
	}
	return lines
}

// ReservationPulseSig hashes active reservations for inject dedup.
func ReservationPulseSig(reservations []api.BoardReservationEntry) string {
	parts := make([]string, 0, len(reservations))
	for _, r := range reservations {
		parts = append(parts, r.JobID+":"+r.Path)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
