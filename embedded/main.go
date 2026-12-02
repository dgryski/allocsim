// Replays the embedded trace, for targets without stdin or flags. The trace is
// parsed while replaying, since a parsed copy may not fit in RAM.
package main

import (
	_ "embed"
	"strings"

	"github.com/dgryski/allocsim/replay"
)

//go:embed trace.txt
var trace string

// Set at build time with -ldflags "-X main.growth=go".
var growth = "pow2"

func main() {
	err := replay.Run(strings.NewReader(trace), replay.Options{Growth: growth, GCEvery: 100, Report: 100})
	if err != nil {
		println(err.Error())
	}
}
