package evaluator

import (
	"encoding/json"
	"testing"
)

// A value read again after a change that left it as it was reads as the
// same converted value, and the second conversion's records are dropped.
func TestReadAgainKeepsMatchingReading(t *testing.T) {
	env := NewEnvironment()
	env.ReadGoValues(nil)
	typed := []string{"a", "b"}
	shaped := map[string]any{"tags": []string{"x"}}
	items := []map[string]any{{"id": 1.0}}
	read := func() [3]any { return [3]any{env.readAll(typed), env.readAll(shaped), env.readTop(items)} }
	first := read()
	origins := env.GoOrigins()
	made := len(origins.made)
	origins.changes++
	second := read()
	for i := range first {
		if !unconverted(second[i], first[i]) {
			t.Fatalf("reading %d was converted again: %v", i, second[i])
		}
	}
	if len(origins.made) != made {
		t.Fatalf("%d records after reading again, want %d", len(origins.made), made)
	}
	typed[0], shaped["tags"], items[0] = "c", []string{"y"}, map[string]any{"id": 2.0}
	origins.changes++
	third := read()
	for i, want := range []string{`["c","b"]`, `{"tags":["y"]}`, `[{"id":2}]`} {
		got, err := json.Marshal(third[i])
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("reading %d after a change: %s, want %s", i, got, want)
		}
	}
}
