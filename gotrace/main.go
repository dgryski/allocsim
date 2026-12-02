// Converts a Go execution trace recorded with GODEBUG=traceallocfree=1
// to the allocsim trace format.
package main

import (
	"bufio"
	"bytes"
	"container/heap"
	"encoding/binary"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"

	"golang.org/x/exp/trace"
)

// Go size classes from internal/runtime/gc/sizeclasses.go (Go 1.26+).
var sizeClassToSize = [68]uint32{
	0, 8, 16, 24, 32, 48, 64, 80, 96, 112, 128, 144, 160, 176, 192, 208,
	224, 240, 256, 288, 320, 352, 384, 416, 448, 480, 512, 576, 640, 704,
	768, 896, 1024, 1152, 1280, 1408, 1536, 1792, 2048, 2304, 2688, 3072,
	3200, 3456, 4096, 4864, 5376, 6144, 6528, 6784, 6912, 8192, 9472, 9728,
	10240, 10880, 12288, 13568, 14336, 16384, 18432, 19072, 20480, 21760,
	24576, 27264, 28672, 32768,
}

type typeInfo struct {
	addr     uint64
	size     uint64
	ptrBytes uint64
	name     string
}

type spanInfo struct {
	spanID    uint64
	npages    uint64
	baseOff   uint64
	elemSize  uint64
	sizeClass uint64
	noscan    bool
	slots     map[uint64][]liveObj
}

type liveObj struct {
	id   int
	size uint32
}

type intHeap []int

func (h intHeap) Len() int           { return len(h) }
func (h intHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h intHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *intHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *intHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

type converter struct {
	includeSnapshot bool
	recycle         bool
	leak            bool
	sitesOut        string

	pageSize     uint64
	minHeapAlign uint64

	types      map[uint64]typeInfo
	pageToSpan map[uint64]*spanInfo
	loose      map[uint64][]liveObj
	snapSeen   map[uint64]bool

	freeIDs intHeap
	nextID  int
	lines   bytes.Buffer

	siteMap  map[uint64]int
	nextSite int
	siteLog  []int

	allocs      uint64
	frees       uint64
	typedAllocs uint64
	tinyPacked  uint64
	skippedFree uint64
	distinctTyp map[uint64]struct{}
}

func newConverter() *converter {
	return &converter{
		pageSize:     8192,
		minHeapAlign: 8,
		types:        map[uint64]typeInfo{},
		pageToSpan:   map[uint64]*spanInfo{},
		loose:        map[uint64][]liveObj{},
		snapSeen:     map[uint64]bool{},
		siteMap:      map[uint64]int{},
		distinctTyp:  map[uint64]struct{}{},
	}
}

func (c *converter) allocID() int {
	if c.recycle && len(c.freeIDs) > 0 {
		return heap.Pop(&c.freeIDs).(int)
	}
	id := c.nextID
	c.nextID++
	return id
}

func (c *converter) emitFree(id int) {
	c.frees++
	c.lines.WriteString("f ")
	c.lines.WriteString(strconv.Itoa(id))
	c.lines.WriteByte('\n')
	if c.recycle {
		heap.Push(&c.freeIDs, id)
	}
}

func (c *converter) siteFor(typ typeInfo, hasTyp bool, elemSize uint64) int {
	var key uint64
	if hasTyp && typ.addr != 0 {
		key = typ.addr
	} else {
		key = (1 << 63) | elemSize
	}
	s, ok := c.siteMap[key]
	if !ok {
		s = c.nextSite
		c.nextSite++
		c.siteMap[key] = s
	}
	return s
}

func (c *converter) parseBatches(batches []trace.ExperimentalBatch) error {
	if len(batches) == 0 {
		return nil
	}
	clear(c.types)
	for _, b := range batches {
		if len(b.Data) == 0 {
			continue
		}
		r := bytes.NewReader(b.Data)
		kind, err := r.ReadByte()
		if err != nil {
			return err
		}
		switch kind {
		case 0: // traceAllocFreeTypesBatch
			for r.Len() > 0 {
				id, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				addr, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				size, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				ptrBytes, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				nameLen, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				if nameLen > uint64(r.Len()) {
					return fmt.Errorf("truncated type name in AllocFree batch")
				}
				nameBuf := make([]byte, nameLen)
				if _, err := io.ReadFull(r, nameBuf); err != nil {
					return err
				}
				c.types[id] = typeInfo{
					addr:     addr,
					size:     size,
					ptrBytes: ptrBytes,
					name:     string(nameBuf),
				}
			}
		case 1: // traceAllocFreeInfoBatch
			for r.Len() >= 4 {
				if _, err := binary.ReadUvarint(r); err != nil {
					return err
				}
				pageSize, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				minAlign, err := binary.ReadUvarint(r)
				if err != nil {
					return err
				}
				if _, err := binary.ReadUvarint(r); err != nil {
					return err
				}
				if pageSize != 0 {
					c.pageSize = pageSize
				}
				if minAlign != 0 {
					c.minHeapAlign = minAlign
				}
			}
		}
	}
	return nil
}

func (c *converter) onSpan(spanID, npages, kindClass uint64, isSnapshot bool) {
	if existing := c.pageToSpan[spanID]; existing != nil && existing.spanID == spanID {
		if isSnapshot && existing.npages == npages {
			return
		}
		c.onSpanFree(spanID)
	}
	if kindClass == 1 || npages == 0 {
		return
	}
	spanClass := kindClass >> 1
	sizeClass := spanClass >> 1
	noscan := (spanClass & 1) != 0
	var elemSize uint64
	if sizeClass == 0 {
		elemSize = npages * c.pageSize
	} else if sizeClass < uint64(len(sizeClassToSize)) {
		elemSize = uint64(sizeClassToSize[sizeClass])
	}
	if elemSize == 0 {
		elemSize = c.minHeapAlign
	}
	s := &spanInfo{
		spanID:    spanID,
		npages:    npages,
		baseOff:   spanID * c.pageSize,
		elemSize:  elemSize,
		sizeClass: sizeClass,
		noscan:    noscan,
		slots:     map[uint64][]liveObj{},
	}
	for p := uint64(0); p < npages; p++ {
		c.pageToSpan[spanID+p] = s
	}
}

func (c *converter) onSpanFree(spanID uint64) {
	s := c.pageToSpan[spanID]
	if s == nil {
		return
	}
	slotKeys := make([]uint64, 0, len(s.slots))
	for k := range s.slots {
		slotKeys = append(slotKeys, k)
	}
	sort.Slice(slotKeys, func(i, j int) bool { return slotKeys[i] < slotKeys[j] })
	for _, k := range slotKeys {
		for _, obj := range s.slots[k] {
			c.emitFree(obj.id)
		}
	}
	for p := uint64(0); p < s.npages; p++ {
		if c.pageToSpan[s.spanID+p] == s {
			delete(c.pageToSpan, s.spanID+p)
		}
	}
}

func (c *converter) onObjAlloc(objID, typID uint64, isSnapshot bool) {
	addrOff := objID * c.minHeapAlign
	s := c.pageToSpan[addrOff/c.pageSize]

	var slotBase uint64
	var elemSize uint64 = c.minHeapAlign
	noscan := true
	if s != nil {
		slotBase = s.baseOff + ((addrOff-s.baseOff)/s.elemSize)*s.elemSize
		elemSize = s.elemSize
		noscan = s.noscan
	} else {
		slotBase = addrOff
	}

	if isSnapshot {
		if !c.includeSnapshot {
			return
		}
		if s != nil {
			if len(s.slots[slotBase]) > 0 {
				return
			}
		} else if len(c.loose[slotBase]) > 0 {
			return
		}
		if c.snapSeen[slotBase] {
			return
		}
		c.snapSeen[slotBase] = true
	}

	typ, hasTyp := c.types[typID]
	var size uint64
	var hasPtr bool
	if hasTyp && typID != 0 {
		c.typedAllocs++
		if typ.addr != 0 {
			c.distinctTyp[typ.addr] = struct{}{}
		}
		size = typ.size
		hasPtr = typ.ptrBytes > 0
	} else {
		size = elemSize
		hasPtr = !noscan
	}
	if size == 0 {
		size = c.minHeapAlign
	}
	if size > 1<<31-1 {
		size = 1<<31 - 1
	}

	// Go's tiny allocator packs multiple <16B noscan objects into one 16B slot
	// and emits a single HeapObjectFree at the 16B slot base during sweep.
	if s != nil {
		cur := s.slots[slotBase]
		isTinySpan := s.sizeClass == 2 && s.noscan
		if len(cur) > 0 {
			var used uint64
			for _, o := range cur {
				used += uint64(o.size)
			}
			if isTinySpan && !hasPtr && size < 16 && used+size <= 16 {
				c.tinyPacked++
			} else {
				for _, o := range cur {
					c.emitFree(o.id)
				}
				cur = cur[:0]
			}
		}
		id := c.allocID()
		cur = append(cur, liveObj{id: id, size: uint32(size)})
		s.slots[slotBase] = cur
		c.emitAlloc(id, uint32(size), hasPtr)
	} else {
		for _, o := range c.loose[slotBase] {
			c.emitFree(o.id)
		}
		id := c.allocID()
		c.loose[slotBase] = []liveObj{{id: id, size: uint32(size)}}
		c.emitAlloc(id, uint32(size), hasPtr)
	}
	if c.sitesOut != "" {
		c.siteLog = append(c.siteLog, c.siteFor(typ, hasTyp && typID != 0, elemSize))
	}
}

func (c *converter) emitAlloc(id int, size uint32, hasPtr bool) {
	c.allocs++
	op := "a "
	if hasPtr {
		op = "A "
	}
	c.lines.WriteString(op)
	c.lines.WriteString(strconv.Itoa(id))
	c.lines.WriteByte(' ')
	c.lines.WriteString(strconv.FormatUint(uint64(size), 10))
	c.lines.WriteByte('\n')
}

func (c *converter) onObjFree(objID uint64) {
	addrOff := objID * c.minHeapAlign
	if s := c.pageToSpan[addrOff/c.pageSize]; s != nil {
		slotBase := s.baseOff + ((addrOff-s.baseOff)/s.elemSize)*s.elemSize
		objs := s.slots[slotBase]
		if len(objs) == 0 {
			c.skippedFree++
			return
		}
		for _, o := range objs {
			c.emitFree(o.id)
		}
		delete(s.slots, slotBase)
		return
	}
	objs := c.loose[addrOff]
	if len(objs) == 0 {
		c.skippedFree++
		return
	}
	for _, o := range objs {
		c.emitFree(o.id)
	}
	delete(c.loose, addrOff)
}

func (c *converter) finish() {
	if c.leak {
		return
	}
	var ids []int
	seen := map[*spanInfo]bool{}
	for _, s := range c.pageToSpan {
		if seen[s] {
			continue
		}
		seen[s] = true
		for _, objs := range s.slots {
			for _, o := range objs {
				ids = append(ids, o.id)
			}
		}
	}
	for _, objs := range c.loose {
		for _, o := range objs {
			ids = append(ids, o.id)
		}
	}
	sort.Ints(ids)
	for _, id := range ids {
		c.emitFree(id)
	}
}

func main() {
	c := newConverter()
	inPath := flag.String("in", "-", "input Go execution trace, - for stdin")
	outPath := flag.String("o", "-", "output allocsim trace, - for stdout")
	flag.BoolVar(&c.includeSnapshot, "include-snapshot", false, "include pre-existing heap objects from initial trace snapshot")
	flag.BoolVar(&c.recycle, "recycle", false, "reuse freed allocsim ids")
	flag.BoolVar(&c.leak, "leak", false, "leave objects still live at trace end unfreed")
	flag.StringVar(&c.sitesOut, "sites-out", "", "optional file writing one site id per allocation")
	verbose := flag.Bool("v", false, "print conversion summary to stderr")
	flag.Parse()

	in := os.Stdin
	if *inPath != "-" {
		f, err := os.Open(*inPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		in = f
	}

	tr, err := trace.NewReader(in)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	for {
		ev, err := tr.ReadEvent()
		if err == io.EOF {
			break
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		switch ev.Kind() {
		case trace.EventSync:
			if err := c.parseBatches(ev.Sync().ExperimentalBatches["AllocFree"]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		case trace.EventExperimental:
			exp := ev.Experimental()
			if exp.Experiment != "AllocFree" {
				continue
			}
			switch exp.Name {
			case "Span":
				c.onSpan(exp.ArgValue(0).Uint64(), exp.ArgValue(1).Uint64(), exp.ArgValue(2).Uint64(), true)
			case "SpanAlloc":
				c.onSpan(exp.ArgValue(0).Uint64(), exp.ArgValue(1).Uint64(), exp.ArgValue(2).Uint64(), false)
			case "SpanFree":
				c.onSpanFree(exp.ArgValue(0).Uint64())
			case "HeapObject":
				c.onObjAlloc(exp.ArgValue(0).Uint64(), exp.ArgValue(1).Uint64(), true)
			case "HeapObjectAlloc":
				c.onObjAlloc(exp.ArgValue(0).Uint64(), exp.ArgValue(1).Uint64(), false)
			case "HeapObjectFree":
				c.onObjFree(exp.ArgValue(0).Uint64())
			}
		}
	}

	if c.allocs == 0 {
		fmt.Fprintln(os.Stderr, "gotrace: 0 HeapObjectAlloc events found (record trace with GODEBUG=traceallocfree=1)")
		os.Exit(1)
	}
	c.finish()

	out := os.Stdout
	if *outPath != "-" {
		f, err := os.Create(*outPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		out = f
	}
	bw := bufio.NewWriter(out)
	bw.WriteString("n " + strconv.Itoa(c.nextID) + "\n")
	bw.Write(c.lines.Bytes())
	if err := bw.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if c.sitesOut != "" {
		sf, err := os.Create(c.sitesOut)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		sbw := bufio.NewWriter(sf)
		for _, s := range c.siteLog {
			sbw.WriteString(strconv.Itoa(s))
			sbw.WriteByte('\n')
		}
		if err := sbw.Flush(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		sf.Close()
	}

	if *verbose {
		fmt.Fprintf(os.Stderr, "gotrace: allocs=%d frees=%d ids=%d typed=%d (%.1f%%) distinct_types=%d tiny_packed=%d skipped_pretrace_frees=%d\n",
			c.allocs, c.frees, c.nextID, c.typedAllocs, 100*float64(c.typedAllocs)/float64(c.allocs),
			len(c.distinctTyp), c.tinyPacked, c.skippedFree)
	}
}
