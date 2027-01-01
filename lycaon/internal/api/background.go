package api

import (
	"context"
	"fmt"
	"strings"
	"sync"
)

// ShuttingDown closes when StopBackground runs. Shutdown waits for active
// handlers without canceling their request contexts, so long-lived handlers
// select on this to return.
func (s *Server) ShuttingDown() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.background.Context().Done()
}

// StopBackground cancels detached work before shutdown drains it.
func (s *Server) StopBackground(ctx context.Context) {
	if s == nil {
		return
	}
	if s.fileBriefings != nil {
		s.fileBriefings.Stop()
	}
	s.background.Stop()
	if s.repoProvider != nil {
		s.repoProvider.Stop()
	}
	s.Sources.Watch.Stop(ctx)
	if s.releaseWatchAttachments != nil {
		s.releaseWatchAttachments()
	}
}

// backgroundParticipant is one kind of background work. Its epoch grows with
// every admission, so a pass that changes none of them admitted nothing.
type backgroundParticipant struct {
	name  string
	epoch func() uint64
	busy  func() bool
}

func (s *Server) backgroundParticipants() []backgroundParticipant {
	participants := []backgroundParticipant{
		{"source watches", s.Sources.Watch.Epoch, s.Sources.Watch.Busy},
		{"file briefings", s.fileBriefings.Epoch, s.fileBriefings.Busy},
		{"server work", s.background.Epoch, s.background.Busy},
	}
	if s.sessions != nil {
		participants = append(participants, backgroundParticipant{"chat turns", s.sessions.Coordinator.TurnEpoch, s.sessions.Coordinator.TurnBusy})
		if s.sessions.Runner != nil {
			participants = append(participants, backgroundParticipant{"chat curation", s.sessions.Runner.Curation.Epoch, s.sessions.Runner.Curation.Busy})
		}
	}
	if s.repoProvider != nil {
		participants = append(participants, backgroundParticipant{"repository analysis", s.repoProvider.Epoch, s.repoProvider.Busy})
	}
	if s.eventOutbox != nil {
		participants = append(participants, backgroundParticipant{"event delivery", s.eventOutbox.Epoch, s.eventOutbox.Busy})
	}
	if s.eventPublisher != nil {
		participants = append(participants, backgroundParticipant{"attention rebuild", s.eventPublisher.AttentionEpoch, s.eventPublisher.AttentionBusy})
	}
	return participants
}

// WaitForBackground drains every host background participant until a pass
// admits no new work. When ctx ends first, its error names the work that had not
// ended.
func (s *Server) WaitForBackground(ctx context.Context) error {
	if s == nil {
		return nil
	}
	participants := s.backgroundParticipants()
	for {
		before := make([]uint64, len(participants))
		for i, participant := range participants {
			before[i] = participant.epoch()
		}
		err := s.backgroundPass(ctx)
		// Check idle states before epochs so a handoff landing after an idle
		// check still shows up as an epoch change.
		var busy []string
		for _, participant := range participants {
			if participant.busy() {
				busy = append(busy, participant.name)
			}
		}
		if err != nil {
			if len(busy) > 0 {
				return fmt.Errorf("background work still active: %s: %w", strings.Join(busy, ", "), err)
			}
			return err
		}
		if len(busy) > 0 {
			continue
		}
		moved := false
		for i, participant := range participants {
			moved = moved || participant.epoch() != before[i]
		}
		if !moved {
			return nil
		}
	}
}

// backgroundPass waits once for every participant, producers first.
func (s *Server) backgroundPass(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var wg sync.WaitGroup
	var watchErr error
	wg.Add(1)
	go func() { defer wg.Done(); watchErr = s.Sources.Watch.Wait(ctx) }()
	if s.fileBriefings != nil {
		wg.Add(1)
		go func() { defer wg.Done(); s.fileBriefings.Wait(ctx) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.background.Wait(ctx)
	}()
	if s.sessions != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.sessions.Coordinator.WaitForTurns(ctx)
		}()
		if s.sessions.Runner != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.sessions.Runner.Curation.Wait(ctx)
			}()
		}
	}
	wg.Wait()
	if watchErr != nil {
		return watchErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Producers above can admit repository analysis. Its settled callback can
	// publish a board before outbox and attention settlement.
	if s.repoProvider != nil {
		if err := s.repoProvider.Wait(ctx); err != nil {
			return err
		}
	}
	// Drain outbox deliveries (and their DELETE commits + OnDelivered hooks)
	// before settling attention rebuilds they may have scheduled.
	if s.eventOutbox != nil {
		if err := s.eventOutbox.Wait(ctx); err != nil {
			return err
		}
	}
	// Detached work and outbox OnDelivered hooks may have scheduled an attention rebuild.
	s.eventPublisher.SettleAttention(ctx)
	return ctx.Err()
}
