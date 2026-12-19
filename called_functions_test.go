package gnata_test

import (
	"slices"
	"testing"

	"github.com/recolabs/gnata"
)

func TestCalledFunctions(t *testing.T) {
	testCases := []struct {
		desc string
		expr string
		want []string
	}{
		{desc: "a call", expr: `$foo(a)`, want: []string{"foo"}},
		{desc: "each branch", expr: `a ? $one(b) : $two(c)`, want: []string{"one", "two"}},
		{desc: "builtins too, once", expr: `$string($length(a)) & $string(b)`, want: []string{"string", "length"}},
		{desc: "applied with ~>", expr: `a ~> $bar ~> $baz(1)`, want: []string{"bar", "baz"}},
		{desc: "a partial application", expr: `$p(?, 1)`, want: []string{"p"}},
		{desc: "inside a lambda", expr: `$map(a, function($v) { $q($v) })`, want: []string{"map", "q"}},
		{desc: "not what it binds", expr: `($f := function($x) { $x }; $f(1) & $g(2))`, want: []string{"g"}},
		{desc: "not a function passed as a value", expr: `$map(a, $h)`, want: []string{"map"}},
		{desc: "none", expr: `a.b = 1`},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatalf("Compile: %v", err)
			}
			if got := expr.CalledFunctions(); !slices.Equal(got, tC.want) {
				t.Fatalf("CalledFunctions() = %v, want %v", got, tC.want)
			}
		})
	}
}

func TestIsBuiltin(t *testing.T) {
	for name, want := range map[string]bool{"string": true, "substringBefore": true, "myFunction": false, "": false} {
		if got := gnata.IsBuiltin(name); got != want {
			t.Fatalf("IsBuiltin(%q) = %v, want %v", name, got, want)
		}
	}
}
