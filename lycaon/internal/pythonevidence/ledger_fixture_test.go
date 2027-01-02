package pythonevidence

func (l *ExecutionLedger) DeliveredBytes() []BytesDeliveredFact {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]BytesDeliveredFact(nil), l.deliveredBytes...)
}
