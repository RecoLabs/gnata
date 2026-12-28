//go:build gnata_nodecimal

// Package decimal is a stub: this build leaves out decimal arithmetic, and with it
// internal/third_party/apd and its setup at startup. Compile refuses a decimal
// precision, so nothing here gets a number to work on.
package decimal

import (
	"encoding/json"
	"errors"
	"math/big"
)

// Enabled is a constant, so the compiler drops the code it guards.
const Enabled = false

// The limits of decimal.go, which the callers left in the build still name.
const (
	MinPrecision   = 17
	MaxPrecision   = 100
	MaxIntegerBits = 1028
)

var (
	ErrOverflow  = errors.New("decimal: overflow")
	ErrUndefined = errors.New("decimal: undefined")
)

type Decimal struct{}

func NewInt(int64) Decimal                            { return Decimal{} }
func Parse[S string | []byte](S, int) (Decimal, bool) { return Decimal{}, false }
func FromValue(any, int) (Decimal, bool)              { return Decimal{}, false }
func FromBig(*big.Int, int) (Decimal, bool)           { return Decimal{}, false }
func IsCanonical(string, int) bool                    { return false }
func (Decimal) Sign() int                             { return 0 }
func (Decimal) String(int) string                     { return "" }
func (Decimal) JSString() string                      { return "" }
func (Decimal) Value(int) json.Number                 { return "" }
func (Decimal) Neg() Decimal                          { return Decimal{} }
func (Decimal) Abs() Decimal                          { return Decimal{} }
func (Decimal) Cmp(Decimal) int                       { return 0 }
func (Decimal) Add(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Sub(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Mul(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Quo(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Rem(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Pow(Decimal, int) (Decimal, error)     { return Decimal{}, ErrUndefined }
func (Decimal) Sqrt(int) (Decimal, error)             { return Decimal{}, ErrUndefined }
func (Decimal) RoundPlaces(int, int) (Decimal, error) { return Decimal{}, ErrUndefined }
func (Decimal) Int64() (int64, bool)                  { return 0, false }
func (Decimal) Floor(int) Decimal                     { return Decimal{} }
func (Decimal) Ceil(int) Decimal                      { return Decimal{} }
func (Decimal) Adjusted() int                         { return 0 }
func (Decimal) Shift(int) (Decimal, bool)             { return Decimal{}, false }
func (Decimal) Fixed(int, int) (string, error)        { return "", ErrUndefined }
