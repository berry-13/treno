package core

import "fmt"

// NullF is a nullable JS number.
type NullF struct {
	V     float64
	Valid bool
}

// NullS is a nullable JS string.
type NullS struct {
	V     string
	Valid bool
}

func F64(v float64) NullF { return NullF{v, true} }
func S(v string) NullS    { return NullS{v, true} }
func (n NullF) Ptr() *float64 {
	if !n.Valid {
		return nil
	}
	v := n.V
	return &v
}
func (n NullF) Or(d float64) float64 {
	if n.Valid {
		return n.V
	}
	return d
}
func (n NullS) Or(d string) string {
	if n.Valid {
		return n.V
	}
	return d
}

// Coalesce returns the first valid value (JS a ?? b ?? ...).
func Coalesce(ns ...NullF) NullF {
	for _, n := range ns {
		if n.Valid {
			return n
		}
	}
	return NullF{}
}

func CoalesceS(ns ...NullS) NullS {
	for _, n := range ns {
		if n.Valid {
			return n
		}
	}
	return NullS{}
}

// Any converts to a value for SQL binding / JSON: nil when invalid.
func (n NullF) Any() any {
	if n.Valid {
		return n.V
	}
	return nil
}
func (n NullS) Any() any {
	if n.Valid {
		return n.V
	}
	return nil
}

// Catch runs fn and converts a panic into an error (JS try/catch).
func Catch(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(error); ok {
				err = e
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	fn()
	return nil
}

// MustS unwraps (string, error), panicking on error.
func MustS(s string, err error) string {
	if err != nil {
		panic(err)
	}
	return s
}

// ErrStr is String(e) for an Error thrown in JS.
func ErrStr(err error) string {
	if err == nil {
		return "Error"
	}
	return "Error: " + err.Error()
}

// NullB is a nullable JS boolean.
type NullB struct {
	V     bool
	Valid bool
}

func B(v bool) NullB { return NullB{v, true} }

// Any is the JSON/SQL value: nil, true or false.
func (n NullB) Any() any {
	if !n.Valid {
		return nil
	}
	return n.V
}

// Int01 maps to SQLite 1/0/NULL (x == null ? null : (x ? 1 : 0)).
func (n NullB) Int01() any {
	if !n.Valid {
		return nil
	}
	if n.V {
		return float64(1)
	}
	return float64(0)
}
