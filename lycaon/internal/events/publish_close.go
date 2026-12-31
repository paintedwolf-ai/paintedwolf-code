package events

import "context"

// Close cancels pending projections and drains active deliveries within ctx's deadline.
func (p *Publisher) Close(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.closed.Store(true)
	p.attentionMu.Lock()
	if p.attentionTimer != nil {
		if p.attentionTimer.Stop() {
			p.attentionInFlight--
		}
		p.attentionTimer = nil
	}
	p.attentionMu.Unlock()
	p.messagePatchesMu.Lock()
	patches := p.messagePatches
	if patches != nil {
		patches.stop()
	}
	p.messagePatchesMu.Unlock()
	done := make(chan struct{})
	go func() {
		p.waitAttentionIdle(ctx)
		if patches != nil {
			patches.wg.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
		if p.AttentionBusy() {
			if err := ctx.Err(); err != nil {
				return err
			}
			return context.Canceled
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
