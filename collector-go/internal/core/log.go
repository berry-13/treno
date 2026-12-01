package core

import (
	"os"
	"strings"
	"sync"
	"time"
)

var logMu sync.Mutex

// LogOut can be redirected (replay harness silences logs).
var LogOut = os.Stdout

// Log writes one JSON line {"t","level","msg",...fields} exactly like
// packages/core/src/log.ts. Fields keep the caller's order.
func Log(level, msg string, fields ...KV) {
	o := make(Obj, 0, 3+len(fields))
	o = append(o, KV{"t", time.UnixMilli(Now()).UTC().Format("2006-01-02T15:04:05.000Z")}, KV{"level", level}, KV{"msg", msg})
	// spread semantics: a later key overrides an earlier one in place
	for _, f := range fields {
		replaced := false
		for i := range o {
			if o[i].K == f.K {
				o[i].V = f.V
				replaced = true
				break
			}
		}
		if !replaced {
			o = append(o, f)
		}
	}
	var b strings.Builder
	b.WriteString(Stringify(o))
	b.WriteByte('\n')
	logMu.Lock()
	_, _ = LogOut.WriteString(b.String())
	logMu.Unlock()
}

func Info(msg string, f ...KV)  { Log("info", msg, f...) }
func Warn(msg string, f ...KV)  { Log("warn", msg, f...) }
func Error(msg string, f ...KV) { Log("error", msg, f...) }

// F builds a log field.
func F(k string, v any) KV { return KV{k, v} }
