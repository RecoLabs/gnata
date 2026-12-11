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
	trie := evaluator.ReadTrie(nil).Add([]string{"items", "id"}).Add([]string{"meta"})
	allocs := testing.AllocsPerRun(100, func() {
		if _, changed := evaluator.ConvertGoInput(data); changed {
			t.Fatal("ConvertGoInput changed a JSON-shaped value")
		}
		if _, changed := evaluator.ConvertGoInputAlong(data, trie); changed {
			t.Fatal("ConvertGoInputAlong changed a JSON-shaped value")
		}
	})
	if allocs != 0 {
		t.Fatalf("got %v allocations, want 0", allocs)
	}
}

// Along a trie, values off its paths are left as they are, and the maps
// and arrays on the way to a converted value are copies.
func TestConvertGoInputAlong(t *testing.T) {
	inner := map[string]any{"n": 1, "skip": []int{1}}
	data := map[string]any{"a": []any{inner}, "b": []int{2}}
	trie := evaluator.ReadTrie(nil).Add([]string{"a", "n"})
	out, changed := evaluator.ConvertGoInputAlong(data, trie)
	if !changed {
		t.Fatal("want a change")
	}
	got := out.(map[string]any)
	if _, ok := got["b"].([]int); !ok {
		t.Fatalf("b, off the paths, was converted to %#v", got["b"])
	}
	item := got["a"].([]any)[0].(map[string]any)
	if item["n"] != json.Number("1") {
		t.Fatalf("a.n is %#v, want json.Number(\"1\")", item["n"])
	}
	if _, ok := item["skip"].([]int); !ok {
		t.Fatalf("a.skip, off the paths, was converted to %#v", item["skip"])
	}
	if inner["n"] != 1 {
		t.Fatal("the caller's map was modified")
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
		evaluator.ConvertGoInput(data)
	}
}
