package gnata_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/recolabs/gnata"
)

// deepNesting levels overflow the stack limitStack sets in a walk that
// recurses once per level, which Go cannot recover from.
const deepNesting = 200_000

// deepBuilt is an expression building deepNesting nested objects.
var deepBuilt = `$reduce([1..` + strconv.Itoa(deepNesting) + `], function($a, $x){{"a": $a}}, 1)`

// A built object returned as a result marshals with gnata's own encoder.
func TestDeepNestingMarshal(t *testing.T) {
	limitStack(t)
	e, err := gnata.Compile(deepBuilt)
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	got, err := e.Eval(context.Background(), nil)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	m, ok := got.(json.Marshaler)
	if !ok {
		t.Fatalf("result is %T, want a json.Marshaler", got)
	}
	out, err := m.MarshalJSON()
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := strings.Repeat(`{"a":`, deepNesting) + "1" + strings.Repeat("}", deepNesting); string(out) != want {
		t.Fatal("marshaled JSON differs from the built object")
	}
}

func deepArray() any {
	return deepArrayOf(1.0)
}

// deepArrayOf nests leaf in deepNesting arrays.
func deepArrayOf(leaf any) any {
	v := leaf
	for range deepNesting {
		v = []any{v}
	}
	return v
}

func deepObject() any {
	return deepObjectOf(1.0)
}

// deepObjectOf nests leaf in deepNesting objects.
func deepObjectOf(leaf any) any {
	v := leaf
	for range deepNesting {
		v = map[string]any{"a": v}
	}
	return v
}

func TestDeepNesting(t *testing.T) {
	limitStack(t)
	arrayJSON := strings.Repeat("[", deepNesting) + "1" + strings.Repeat("]", deepNesting)
	objectJSON := strings.Repeat(`{"a":`, deepNesting) + "1" + strings.Repeat("}", deepNesting)
	testCases := []struct {
		desc string
		expr string
		data any
		want any
	}{
		{desc: "encode an array", expr: "$length($string($))", data: deepArray(), want: float64(len(arrayJSON))},
		{desc: "encode an object", expr: "$length($string($))", data: deepObject(), want: float64(len(objectJSON))},
		{desc: "compare arrays", expr: "$[0] = $[1]", data: []any{deepArray(), deepArray()}, want: true},
		{desc: "compare objects", expr: "$[0] = $[1]", data: []any{deepObject(), deepObject()}, want: true},
		{desc: "descendants of an array", expr: "$count([**])", data: deepArray(), want: 1.0},
		{desc: "descendants of an object", expr: "$count([**])", data: deepObject(), want: float64(deepNesting + 1)},
		{desc: "encode built objects", expr: "$length($string(" + deepBuilt + "))", want: float64(len(objectJSON))},
		{desc: "compare built objects", expr: "($f := function(){" + deepBuilt + "}; $f() = $f())", want: true},
		{desc: "field over nested arrays", expr: "a", data: deepArrayOf(map[string]any{"a": 1.0}), want: 1.0},
		{
			desc: "transform an object", expr: `$length($string($ ~> |$|{"b": 1}|))`, data: deepObject(),
			want: float64(len(objectJSON) + len(`,"b":1`)),
		},
		{
			desc: "transform with a built update", expr: `$length($string({} ~> |$|{"b": ` + deepBuilt + `}|))`,
			want: float64(len(`{"b":}`) + len(objectJSON)),
		},
		{
			desc: "transform binding a built update",
			expr: `($d := ` + deepBuilt + `; $length($string({} ~> |$|($v := $d; {"b": $v})|)))`,
			want: float64(len(`{"b":}`) + len(objectJSON)),
		},
		{
			desc: "transform binding its pattern",
			expr: `($d := ` + deepBuilt + `; $length($string({"x": {}} ~> |x@$o|{"b": $d}|)))`,
			want: float64(len(`{"x":{},"b":}`) + len(objectJSON)),
		},
		{
			desc: "transform with an update leading to its target",
			expr: `$length($string({} ~> |$|($t := $; {"b": ` +
				`$reduce([1..` + strconv.Itoa(deepNesting) + `], function($a, $x){{"a": $a}}, $t)})|))`,
			want: float64(len(`{"b":}`) + len(objectJSON) - len("1") + len("{}")),
		},
		{desc: "boolean of an array", expr: "$boolean($)", data: deepArrayOf(0.0), want: false},
		{desc: "flatten an array", expr: "$count($flatten($))", data: deepArray(), want: 1.0},
		{desc: "convert a Go int deep in arrays", expr: "$length($string($))", data: deepArrayOf(1), want: float64(len(arrayJSON))},
		{desc: "convert a Go int deep in objects", expr: "$length($string($))", data: deepObjectOf(1), want: float64(len(objectJSON))},
		{desc: "convert along a path deep in arrays", expr: "a + 1", data: deepArrayOf(map[string]any{"a": 1}), want: 2.0},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			e, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatalf("compile: %v", err)
			}
			got, err := e.Eval(context.Background(), tC.data)
			if err != nil {
				t.Fatalf("eval: %v", err)
			}
			if got != tC.want {
				t.Fatalf("got %v, want %v", got, tC.want)
			}
		})
	}
}

func TestDeepNestingDeepEqual(t *testing.T) {
	limitStack(t)
	if !gnata.DeepEqual(deepArray(), deepArray()) {
		t.Fatal("deep arrays differ")
	}
	if !gnata.DeepEqual(deepObject(), deepObject()) {
		t.Fatal("deep objects differ")
	}
}

// A custom function's argument and NormalizeValue's result are normalized
// copies of a built object.
func TestDeepNestingNormalize(t *testing.T) {
	limitStack(t)
	isMap := func(args []any, _ any) (any, error) {
		_, ok := args[0].(map[string]any)
		return ok, nil
	}
	env := gnata.NewCustomEnv(map[string]gnata.CustomFunc{"isMap": isMap})
	e, err := gnata.Compile("$isMap(" + deepBuilt + ")")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	got, err := e.EvalWithCustomFuncs(context.Background(), nil, env)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if got != true {
		t.Fatalf("custom function got %v, want true", got)
	}
	if e, err = gnata.Compile(deepBuilt); err != nil {
		t.Fatalf("compile: %v", err)
	}
	built, err := e.Eval(context.Background(), nil)
	if err != nil {
		t.Fatalf("eval: %v", err)
	}
	if !gnata.DeepEqual(gnata.NormalizeValue(built), deepObject()) {
		t.Fatal("normalized object differs")
	}
}

// EvalBytes resolves a plain field path on the raw JSON, without decoding it,
// under a 2 MB stack limit.
func TestDeepNestingFieldPathBytes(t *testing.T) {
	const depth = deepNesting
	limitStackTo(t, 2<<20)
	e, err := gnata.Compile("a")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	data := strings.Repeat("[", depth) + `{"a":1}` + strings.Repeat("]", depth)
	got, err := e.EvalBytes(context.Background(), json.RawMessage(data))
	if err != nil {
		t.Fatalf("eval bytes: %v", err)
	}
	if fmt.Sprint(got) != "1" {
		t.Fatalf("got %v, want 1", got)
	}
}

// Past the fast decoder's depth limit, decoding falls back to encoding/json's
// token decoder, which errors on input this deep from Go 1.27 and accepts it
// before. Either way it must not overflow the stack.
func TestDeepNestingDecode(t *testing.T) {
	if skipDeepDecode {
		t.Skip("the fast decoder recurses up to its depth limit, which can exceed TinyGo's fixed stack")
	}
	limitStack(t)
	e, err := gnata.Compile("$length($string($))")
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	testCases := []struct {
		desc string
		data string
	}{
		{desc: "array", data: strings.Repeat("[", deepNesting) + "1" + strings.Repeat("]", deepNesting)},
		{desc: "object", data: strings.Repeat(`{"a":`, deepNesting) + "1" + strings.Repeat("}", deepNesting)},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			got, err := e.EvalBytes(context.Background(), json.RawMessage(tC.data))
			if err != nil {
				if !strings.Contains(err.Error(), "exceeded max depth") {
					t.Fatalf("eval bytes: %v", err)
				}
				return
			}
			if got != float64(len(tC.data)) {
				t.Fatalf("got %v, want %d", got, len(tC.data))
			}
		})
	}
}
