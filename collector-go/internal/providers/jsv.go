package providers

import (
	"fmt"
	"math"

	"github.com/berry-13/treno/collector-go/internal/core"
)

// typeError mirrors the TypeError JS throws on property access of null.
type typeError struct{ msg string }

func (e typeError) Error() string { return e.msg }

// prop is `v.k` on a parsed JSON value: throws (panics) on null/undefined,
// undefined on primitives/arrays, the property value on objects.
func prop(v any, k string) any {
	switch t := v.(type) {
	case nil:
		panic(typeError{fmt.Sprintf("TypeError: Cannot read properties of null (reading '%s')", k)})
	case core.Obj:
		if x, ok := t.Get(k); ok {
			return x
		}
		return core.Undefined
	}
	if v == core.Undefined {
		panic(typeError{fmt.Sprintf("TypeError: Cannot read properties of undefined (reading '%s')", k)})
	}
	return core.Undefined
}

// orEmpty is `(v ?? {})`.
func orEmpty(v any) any {
	if v == nil || v == core.Undefined {
		return core.Obj{}
	}
	return v
}

func isNullish(v any) bool { return v == nil || v == core.Undefined }

func isArray(v any) ([]any, bool) {
	a, ok := v.([]any)
	return a, ok
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
