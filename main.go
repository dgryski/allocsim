// Replays an allocation trace from stdin through the runtime allocator and
// collector. It reports heap use and fragmentation, time per event and per
// allocation, collection counts and, with -latency, a histogram of allocation
// latency, which includes collections triggered inside an allocation.
// See gentrace for the trace format.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/dgryski/allocsim/replay"
)

func main() {
	var o replay.Options
	flag.IntVar(&o.GCEvery, "gc", 0, "run runtime.GC every N events, 0 to leave it to the runtime")
	flag.StringVar(&o.Growth, "growth", "pow2", "slice capacity policy: pow2, 1.25, 1.5 or go")
	flag.IntVar(&o.Report, "report", 10000, "print heap stats every N events, 0 for only the final line (use 0 for timing)")
	flag.BoolVar(&o.Preparse, "preparse", true, "parse the whole trace before replaying, so parsing is not timed")
	flag.BoolVar(&o.Latency, "latency", false, "time each allocation and print a latency histogram (adds two clock reads per allocation)")
	flag.IntVar(&o.Repeat, "repeat", 1, "replay the trace N times (needs -preparse)")
	flag.Parse()

	if err := replay.Run(os.Stdin, o); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
