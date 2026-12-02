package secretcap

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"math/rand"
	"testing"
)

func BenchmarkEchoScreen(b *testing.B) {
	gen := rand.New(rand.NewSource(7))
	raw := make([]byte, 6<<20)
	gen.Read(raw)
	encoded := []byte(base64.StdEncoding.EncodeToString(raw))
	line := []byte(`{"id": 12345, "name": "example item", "tags": ["a", "b"], "ok": true}` + "\n")
	jsonBody := bytes.Repeat(line, (8<<20)/len(line))
	for _, count := range []int{0, 1, 5, 20} {
		r := &Resolution{values: make(map[string]resolvedValue)}
		for i := range count {
			var v [24]byte
			gen.Read(v[:])
			id := fmt.Sprintf("%08d-0000-4000-8000-000000000000", i)
			r.values[id] = resolvedValue{value: base64.RawURLEncoding.EncodeToString(v[:])}
		}
		var s EchoScreen
		s.Add(r)
		for _, tc := range []struct {
			name string
			body []byte
		}{{"json", jsonBody}, {"base64", encoded}, {"binary", raw}} {
			b.Run(fmt.Sprintf("%d/%s", count, tc.name), func(b *testing.B) {
				b.SetBytes(int64(len(tc.body)))
				b.ReportAllocs()
				for b.Loop() {
					n, err := io.Copy(io.Discard, s.Reader(bytes.NewReader(tc.body)))
					if err != nil || n != int64(len(tc.body)) {
						b.Fatal("screen changed benchmark input")
					}
				}
				b.ReportMetric(float64(len(tc.body))*float64(b.N)/(1<<20)/b.Elapsed().Seconds(), "MiB/s")
			})
		}
	}
}
