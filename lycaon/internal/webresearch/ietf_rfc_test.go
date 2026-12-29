package webresearch

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestIETFRFCParallelFiltersRespectMaxResults(t *testing.T) {
	srv := withProviderHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		prefix := "a"
		if q.Get("abstract__icontains") != "" {
			prefix = "b"
		}
		type doc struct {
			Name      string `json:"name"`
			Title     string `json:"title"`
			Abstract  string `json:"abstract"`
			RFCNumber int    `json:"rfc_number"`
		}
		var objs []doc
		for i := 1; i <= 5; i++ {
			num := i
			if prefix == "b" {
				num = 100 + i
			}
			objs = append(objs, doc{
				Name:      fmt.Sprintf("rfc%d", num),
				Title:     fmt.Sprintf("Spec %s-%d", prefix, i),
				Abstract:  "transport protocol",
				RFCNumber: num,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"objects": objs})
	})

	p := newIETFRFCProvider(srv.exchange)
	settings := Settings{
		Config:                map[string]map[string]string{ietfRFCProviderID: {"endpoint": srv.URL}},
		PerProviderTimeoutSec: 5,
	}
	const wantMax = 3
	out := p.Search(context.Background(), settings, "transport protocol", wantMax)
	if !out.ok {
		t.Fatalf("ietf_rfc search failed: %+v", out)
	}
	if len(out.hits) != wantMax {
		t.Fatalf("hits = %d, want %d (must not exceed maxResults across parallel filters)", len(out.hits), wantMax)
	}
}
