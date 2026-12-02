package secretcap

import (
	"strings"
	"testing"
)

func TestEchoScreenConcurrentResolve(t *testing.T) {
	fixture, refs, _ := deliveryFixtures(t, "http_request")
	svc, access := fixture.service, fixture.access
	var screen EchoScreen
	r, err := svc.Resolve(t.Context(), nil, access)
	if err != nil {
		t.Fatalf("create resolution: %v", err)
	}
	done := make(chan struct{})
	start := make(chan struct{})
	go func() {
		close(start)
		for {
			screen.Add(r)
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	<-start
	defer close(done)
	for _, ref := range refs {
		value, err := svc.resolveString(t.Context(), ref, access, r, "/header")
		if err != nil {
			t.Fatalf("resolve next header: %v", err)
		}
		screen.Add(r)
		if readEcho(t, &screen, strings.NewReader(value)) != ref {
			t.Fatal("new binding was not screened")
		}
	}
}
