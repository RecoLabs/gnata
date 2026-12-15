package evaluator_test

import (
	"encoding/json"
	"testing"

	"github.com/recolabs/gnata/internal/evaluator"
)

// A value already in the evaluator's shapes comes back as it is, and
// checking it allocates nothing.
func TestConvertGoInputJSONShaped(t *testing.T) {
	items := make([]any, 100)
	for i := range items {
		items[i] = map[string]any{"id": float64(i), "tags": []any{"a", json.Number("1"), nil, true}}
	}
	data := map[string]any{"items": items, "meta": map[string]any{"name": "x"}}
	allocs := testing.AllocsPerRun(100, func() {
		if _, changed := evaluator.ConvertGoInput(data, nil); changed {
			t.Fatal("ConvertGoInput changed a JSON-shaped value")
		}
	})
	if allocs != 0 {
		t.Fatalf("got %v allocations, want 0", allocs)
	}
}

func BenchmarkConvertGoInputJSONShaped(b *testing.B) {
	items := make([]any, 200)
	for i := range items {
		items[i] = map[string]any{"id": float64(i), "lines": []any{map[string]any{"kind": "text"}}}
	}
	data := map[string]any{"items": items}
	b.ReportAllocs()
	for b.Loop() {
		evaluator.ConvertGoInput(data, nil)
	}
}
