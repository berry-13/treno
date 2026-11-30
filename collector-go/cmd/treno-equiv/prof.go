package main

import (
	"os"
	"runtime/pprof"
)

func init() {
	if p := os.Getenv("EQUIV_CPUPROFILE"); p != "" {
		f, _ := os.Create(p)
		_ = pprof.StartCPUProfile(f)
		stopProfile = func() { pprof.StopCPUProfile(); f.Close() }
	}
}

var stopProfile = func() {}
