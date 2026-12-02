// Package replay replays an allocation trace through the runtime allocator and
// collector, and reports heap use, time and collection counts. See gentrace for
// the trace format.
//
// Parsing and reporting avoid the heap, so the only allocations during replay
// are the traced ones and the tables sized by the header. Time spent in
// ReadMemStats, in the header setup and in the final collection is not counted.
// Use a report interval of 0 for timing runs.
package replay

import (
	"errors"
	"io"
	"math/bits"
	"runtime"
	"unsafe"
)

var (
	errGrowth   = errors.New("unknown growth policy")
	errFormat   = errors.New("malformed trace")
	errNoHeader = errors.New("trace event before the n header")
	errRepeat   = errors.New("repeat needs a parsed trace")
)

// Options control a replay.
type Options struct {
	Growth   string // slice capacity policy: pow2, 1.25, 1.5 or go
	GCEvery  int    // run runtime.GC every N events, 0 to leave it to the runtime
	Report   int    // print heap stats every N events, 0 for only the final line
	Preparse bool   // parse the whole trace before replaying it
	Latency  bool   // time every allocation and print a histogram
	Repeat   int    // replay the trace this many times, needs Preparse
}

//go:linkname nanotime runtime.nanotime
func nanotime() int64

// Optional runtime hooks, set by files built with extra tags.
var (
	hookInstall func()
	hookReport  func()
)

type event struct {
	op      byte
	a, b, c uint32
}

type slot struct {
	size, len, cap uint32
}

type parser struct {
	r      io.Reader
	buf    [4096]byte
	pos, n int
}

func (p *parser) byte() (byte, bool) {
	if p.pos == p.n {
		n, _ := p.r.Read(p.buf[:])
		if n == 0 {
			return 0, false
		}
		p.pos, p.n = 0, n
	}
	c := p.buf[p.pos]
	p.pos++
	return c, true
}

// op returns the next non-space byte, or 0 at the end of the trace.
func (p *parser) op() byte {
	for {
		c, ok := p.byte()
		if !ok {
			return 0
		}
		if c > ' ' {
			return c
		}
	}
}

func (p *parser) int() (uint32, bool) {
	c, ok := p.byte()
	for ok && c == ' ' {
		c, ok = p.byte()
	}
	if !ok || c < '0' || c > '9' {
		return 0, false
	}
	var v uint32
	for ok && c >= '0' && c <= '9' {
		v = v*10 + uint32(c-'0')
		c, ok = p.byte()
	}
	return v, true
}

// next parses one event. It returns op 0 at the end of the trace.
func (p *parser) next() (event, error) {
	e := event{op: p.op()}
	var args int
	switch e.op {
	case 0:
		return e, nil
	case 'n', 'f':
		args = 1
	case 'a', 'A', 'c':
		args = 2
	case 'p', 'r':
		args = 3
	default:
		return e, errFormat
	}
	// Fill a local array, not pointers into e, so e does not escape and parsing
	// stays off the heap.
	var vals [3]uint32
	for i := 0; i < args; i++ {
		v, ok := p.int()
		if !ok {
			return e, errFormat
		}
		vals[i] = v
	}
	e.a, e.b, e.c = vals[0], vals[1], vals[2]
	return e, nil
}

func growCap(mode string, newLen, oldCap int) int {
	switch mode {
	case "pow2":
		return 1 << bits.Len(uint(newLen))
	case "1.25":
		return max(newLen, oldCap+oldCap/4)
	case "1.5":
		return max(newLen, oldCap+oldCap/2)
	}
	doubleCap := oldCap + oldCap
	if newLen > doubleCap {
		return newLen
	}
	const threshold = 256
	if oldCap < threshold {
		return doubleCap
	}
	newCap := oldCap
	for newCap < newLen {
		newCap += (newCap + 3*threshold) >> 2
	}
	return newCap
}

type replayer struct {
	o     Options
	rep   int
	bufs  [][]byte
	ptrs  [][]unsafe.Pointer
	slots []slot
	m     runtime.MemStats

	live, peakLive, peakInuse, base uint64
	events, allocs                  int

	// Counters at the header, and time.
	startGC                  uint32
	startMallocs, startBytes uint64
	startPause               uint64
	elapsed, forcedNs        int64
	forced                   int

	lat hist
}

func (r *replayer) show(label string) {
	runtime.ReadMemStats(&r.m)
	if r.m.HeapInuse > r.peakInuse {
		r.peakInuse = r.m.HeapInuse
	}
	var milli uint64
	if r.live != 0 && r.m.HeapInuse > r.base {
		milli = (r.m.HeapInuse - r.base) * 1000 / r.live
	}
	clean := 0
	if r.o.GCEvery != 0 && r.events%r.o.GCEvery == 0 {
		clean = 1 // a collection ran right before this line
	}
	print(label, " rep=", r.rep, " events=", r.events, " live=", r.live, " inuse=", r.m.HeapInuse, " sys=", r.m.HeapSys, " gcs=", r.m.NumGC-r.startGC, " clean=", clean, " ratio=")
	printMilli(milli)
	println()
}

func printMilli(milli uint64) {
	frac := milli % 1000
	print(milli/1000, ".")
	if frac < 100 {
		print("0")
	}
	if frac < 10 {
		print("0")
	}
	print(frac)
}

func (r *replayer) makeBytes(n int) []byte {
	r.allocs++
	if !r.o.Latency {
		return make([]byte, n)
	}
	t := nanotime()
	b := make([]byte, n)
	r.lat.add(uint64(nanotime() - t))
	return b
}

func (r *replayer) makePtrs(size int) []unsafe.Pointer {
	n := max(1, (size+int(unsafe.Sizeof(uintptr(0)))-1)/int(unsafe.Sizeof(uintptr(0))))
	r.allocs++
	if !r.o.Latency {
		return make([]unsafe.Pointer, n)
	}
	t := nanotime()
	p := make([]unsafe.Pointer, n)
	r.lat.add(uint64(nanotime() - t))
	return p
}

// target returns a pointer to the start of object id, or nil if it is not live.
func (r *replayer) target(id uint32) unsafe.Pointer {
	if b := r.bufs[id]; len(b) > 0 {
		return unsafe.Pointer(unsafe.SliceData(b))
	}
	if p := r.ptrs[id]; len(p) > 0 {
		return unsafe.Pointer(unsafe.SliceData(p))
	}
	return nil
}

func (r *replayer) header(n uint32) {
	r.bufs = make([][]byte, n)
	r.ptrs = make([][]unsafe.Pointer, n)
	r.slots = make([]slot, n)
	runtime.GC()
	runtime.ReadMemStats(&r.m)
	r.base = r.m.HeapInuse
	r.startGC = r.m.NumGC
	r.startMallocs = r.m.Mallocs
	r.startBytes = r.m.TotalAlloc
	r.startPause = pauseTotal(&r.m)
	if hookInstall != nil {
		hookInstall()
	}
}

func (r *replayer) addLive(n uint64) {
	r.live += n
	if r.live > r.peakLive {
		r.peakLive = r.live
	}
}

func (r *replayer) apply(e event) error {
	if r.slots == nil {
		return errNoHeader
	}
	if e.a >= uint32(len(r.slots)) || ((e.op == 'r') && e.c >= uint32(len(r.slots))) {
		return errFormat
	}
	sl := &r.slots[e.a]
	switch e.op {
	case 'a':
		r.bufs[e.a] = r.makeBytes(int(e.b))
		sl.size = e.b
		r.addLive(uint64(e.b))
	case 'A':
		r.ptrs[e.a] = r.makePtrs(int(e.b))
		sl.size = e.b
		r.addLive(uint64(e.b))
	case 'p':
		elem, count := int(e.b), int(e.c)
		newLen := int(sl.len) + count
		if newLen > int(sl.cap) {
			newCap := growCap(r.o.Growth, newLen, int(sl.cap))
			buf := r.makeBytes(newCap * elem)
			copy(buf, r.bufs[e.a][:int(sl.len)*elem])
			r.bufs[e.a] = buf
			r.addLive(uint64(len(buf)))
			r.live -= uint64(sl.size)
			sl.size = uint32(len(buf))
			sl.cap = uint32(newCap)
		}
		sl.len = uint32(newLen)
	case 'r':
		p := r.ptrs[e.a]
		if len(p) == 0 {
			return errFormat
		}
		p[int(e.b)%len(p)] = r.target(e.c)
	case 'c':
		if p := r.ptrs[e.a]; len(p) != 0 {
			p[int(e.b)%len(p)] = nil
		}
	case 'f':
		r.bufs[e.a] = nil
		r.ptrs[e.a] = nil
		r.live -= uint64(sl.size)
		*sl = slot{}
	}
	return nil
}

func (r *replayer) run(p *parser, evs []event) error {
	t0 := nanotime()
	for i := 0; ; i++ {
		var e event
		if evs != nil {
			if i == len(evs) {
				break
			}
			e = evs[i]
		} else {
			var err error
			if e, err = p.next(); err != nil {
				return err
			}
			if e.op == 0 {
				break
			}
		}
		if e.op == 'n' {
			r.elapsed += nanotime() - t0
			r.header(e.a)
			t0 = nanotime()
			continue
		}
		if err := r.apply(e); err != nil {
			return err
		}
		r.events++
		if r.o.GCEvery != 0 && r.events%r.o.GCEvery == 0 {
			g := nanotime()
			runtime.GC()
			r.forcedNs += nanotime() - g
			r.forced++
		}
		if r.o.Report != 0 && r.events%r.o.Report == 0 {
			r.elapsed += nanotime() - t0
			r.show("progress")
			t0 = nanotime()
		}
	}
	r.elapsed += nanotime() - t0
	if r.slots == nil {
		return errNoHeader
	}

	runtime.ReadMemStats(&r.m)
	gcs := r.m.NumGC - r.startGC
	mallocs := r.m.Mallocs - r.startMallocs
	bytes := r.m.TotalAlloc - r.startBytes
	pause := pauseTotal(&r.m) - r.startPause
	if hookReport != nil {
		hookReport()
	}

	runtime.GC()
	r.show("final")
	println("peaklive=", r.peakLive, " peakinuse=", r.peakInuse, " base=", r.base)

	print("perf rep=", r.rep, " elapsed_ns=", r.elapsed, " events=", r.events, " allocs=", r.allocs)
	if r.events != 0 {
		print(" ns_per_event=", r.elapsed/int64(r.events))
	}
	if r.allocs != 0 {
		print(" ns_per_alloc=", r.elapsed/int64(r.allocs))
	}
	print(" gcs=", gcs, " forced_gcs=", r.forced, " forced_gc_ns=", r.forcedNs, " mallocs=", mallocs, " alloc_bytes=", bytes)
	if pause != 0 {
		print(" pause_total_ns=", pause)
	}
	preparse, latency := 0, 0
	if evs != nil {
		preparse = 1
	}
	if r.o.Latency {
		latency = 1
	}
	println(" preparse=", preparse, " latency=", latency)
	if r.o.Latency {
		r.lat.print("alloc")
	}
	return nil
}

// Run replays the trace in r.
func Run(rd io.Reader, o Options) error {
	switch o.Growth {
	case "pow2", "1.25", "1.5", "go":
	default:
		return errGrowth
	}
	reps := max(1, o.Repeat)
	if reps > 1 && !o.Preparse {
		return errRepeat
	}
	p := &parser{r: rd}
	var evs []event
	if o.Preparse {
		for {
			e, err := p.next()
			if err != nil {
				return err
			}
			if e.op == 0 {
				break
			}
			evs = append(evs, e)
		}
		// Copy to an exact-size slice. The parsed trace stays in the heap for
		// the whole replay (16 bytes per event, pointer-free, so it is not
		// scanned, but the sweep still walks its blocks), and is counted in base.
		evs = append(make([]event, 0, len(evs)), evs...)
		if len(evs) == 0 {
			return errNoHeader
		}
	}
	for rep := 0; rep < reps; rep++ {
		r := &replayer{o: o, rep: rep}
		err := r.run(p, evs)
		if err != nil {
			return err
		}
	}
	return nil
}
