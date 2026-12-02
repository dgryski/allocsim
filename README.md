# allocsim

Replays an allocation trace through the runtime allocator and collector, to
compare allocator and GC changes on the same workload. It reports heap use and
fragmentation, time per event and per allocation, collection counts, and,
optionally, an allocation latency histogram.

- `gentrace/` writes a synthetic trace (format in its header comment).
- `gotrace/` converts a Go execution trace recorded with
  `GODEBUG=traceallocfree=1`.
- `tracestats/` prints size, lifetime, cohort, heap-shape and pointer
  statistics for a trace.
- `replay/` replays a trace. It is used by `main.go` (trace on stdin) and by
  `embedded/` (trace built in, for boards without stdin or flags).

The replay builds with TinyGo and with Go, so a trace can also be compared
against Go's runtime.

## Use

```
go run ./gentrace -n 100000 -ptr-frac 0.5 -site-skew 3 -o trace.txt
tinygo build -opt=1 -gc=precise -o allocsim .
./allocsim -report 0 -repeat 5 < trace.txt
./allocsim -report 0 -latency < trace.txt
tinygo build -opt=1 -target=wasip1 -o allocsim.wasm .
wasmtime run allocsim.wasm -report 0 < trace.txt
```

Flags: `-gc N` runs `runtime.GC` every N events (0 leaves it to the runtime),
`-report N` prints heap stats every N events, `-growth` sets the slice growth
policy, `-preparse` (default on) parses the trace before replaying,
`-latency` times every allocation, and `-repeat N` replays N times.

gentrace flags beyond sizes and lifetimes:

- `-ptr-frac` is the fraction of objects that hold pointers.
- `-refs` is the mean number of references stored per pointer object, to
  random live objects. References are cleared before their target is freed, so
  live bytes stay exact, but marking follows them.
- `-site-min`, `-site-max` and `-site-skew` set the range of the sites' median
  sizes. A skew above 1 favors small sizes.

## Output

- `progress` and `final`: live bytes, `HeapInuse`, `HeapSys`, collections so
  far, and the in-use to live ratio. `clean=1` means a forced collection ran
  just before the line. Otherwise garbage not yet collected counts as in use.
- `perf`:
  - `elapsed_ns`, `ns_per_event`, `ns_per_alloc`: replay time, including
    collections and forced `runtime.GC` calls.
  - `gcs`: all collections, forced included. `forced_gcs` and `forced_gc_ns`
    are the forced ones.
  - `mallocs`, `alloc_bytes`: from MemStats. `mallocs` should equal `allocs`;
    if not, something other than the trace allocated.
  - `pause_total_ns`: Go only.
- `lat alloc` and `hist alloc` (with `-latency`): per-allocation latency
  quantiles and linlog bins (8 ns steps below 64 ns, then 8 bins per power of
  two). The tail includes collections run inside an allocation, so it is the
  pause an allocating goroutine sees.

## Caveats

- Time excludes the header setup, every `ReadMemStats` (progress lines), and
  the final collection. `ReadMemStats` walks all heap metadata, so use
  `-report 0` for timing.
- The parsed trace stays in the heap during replay: 16 bytes per event,
  pointer-free, counted in `base`. Marking skips it but the sweep walks its
  blocks. Use the same trace when comparing variants.
- `-latency` adds two clock reads per allocation, about 20 to 40 ns natively and
  more on wasm. Take throughput from runs without it.
- Synthetic sizes are lognormal per site. Calibrate `-site-skew` and the size
  flags against real request-size histograms before drawing conclusions about
  small-object paths.
- References are made at allocation time only, and slices never hold or
  receive pointers.
