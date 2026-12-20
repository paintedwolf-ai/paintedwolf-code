package modelcall

import "testing"

func TestSerializationVsPhysicalAttemptDistinction(t *testing.T) {
	t.Run("one serialization with two physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectAnthropic, []byte(`{"messages":[]}`))
		cap.RecordPhysicalAttempt()
		cap.RecordPhysicalAttempt()
		if cap.SerializationCount() != 1 || cap.PhysicalAttemptCount() != 2 {
			t.Fatalf("counts = (%d, %d), want (1, 2)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})

	t.Run("outer reserialization produces two serializations and two physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		for range 2 {
			cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectOpenAICompat, []byte(`{"messages":[]}`))
			cap.RecordPhysicalAttempt()
		}
		if cap.SerializationCount() != 2 || cap.PhysicalAttemptCount() != 2 {
			t.Fatalf("counts = (%d, %d), want (2, 2)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})

	t.Run("refused attempt before send has one serialization and zero physical attempts", func(t *testing.T) {
		cap := &RequestControlCapture{}
		cap.RecordDispatchWithDialect(CompletionRequest{Model: "m"}, WireDialectAnthropic, []byte(`{"messages":[]}`))
		if cap.SerializationCount() != 1 || cap.PhysicalAttemptCount() != 0 {
			t.Fatalf("counts = (%d, %d), want (1, 0)", cap.SerializationCount(), cap.PhysicalAttemptCount())
		}
	})
}
