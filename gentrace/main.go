// Generates a synthetic allocation trace for the allocsim replay.
//
// Output format, one event per line:
//
//	n <count>               header, number of distinct ids
//	a <id> <size>           allocate size bytes without pointers
//	A <id> <size>           allocate size bytes of pointer slots (8 bytes each here)
//	p <id> <elem> <count>   append count elements of elem bytes to slice id
//	r <src> <slot> <dst>    store a pointer to object dst in slot of object src
//	c <src> <slot>          clear slot of object src
//	f <id>                  free (drop the root)
//
// Lifetimes are measured in bytes allocated. For append lines the replay
// decides the capacity, so the clock here counts only the appended elements.
//
// References (-ptr-frac) go from a new pointer object to random live objects,
// never to slices, whose buffers move as they grow. When an object is freed,
// every slot of a live object that points to it is cleared first, so a
// reference never keeps an object alive past its free line, and live bytes
// stay exact. Marking still has to follow the references.
package main

import (
	"bufio"
	"bytes"
	"container/heap"
	"flag"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strconv"
)

type config struct {
	n           int
	seed        int64
	sites       int
	maxSize     int
	tail        float64
	sizeAlpha   float64
	shortMin    float64
	shortMax    float64
	shortMean   float64
	longMin     float64
	lifeAlpha   float64
	immortal    float64
	phaseSites  float64
	phaseLen    int
	appendFrac  float64
	appendChunk float64
	sliceAlpha  float64
	liveCap     int
	recycle     bool
	leak        bool
	out         string
	siteMin     float64
	siteMax     float64
	siteSkew    float64
	ptrFrac     float64
	refs        float64
}

type ref struct{ src, slot, gen int }

type site struct {
	mu, sigma, short float64
	phase            bool
}

type slice struct {
	id, elem, target, len int
}

var elemSizes = []int{1, 1, 2, 4, 4, 8, 8, 16, 24, 32}

type pendingItem struct {
	death   float64
	id, gen int
}

type pendingHeap []pendingItem

func (h pendingHeap) Len() int { return len(h) }
func (h pendingHeap) Less(i, j int) bool {
	a, b := h[i], h[j]
	if a.death != b.death {
		return a.death < b.death
	}
	if a.id != b.id {
		return a.id < b.id
	}
	return a.gen < b.gen
}
func (h pendingHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *pendingHeap) Push(x any)   { *h = append(*h, x.(pendingItem)) }
func (h *pendingHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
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

type orderEntry struct{ id, seq int }

type generator struct {
	c     config
	rng   *rand.Rand
	sites []site
	cum   []float64

	lines   bytes.Buffer
	freeIDs intHeap
	nextID  int
	pending pendingHeap

	// sizes holds the live bytes of every live id. order and born record
	// insertion order so the oldest live id can be found.
	sizes map[int]int
	born  map[int]int
	order []orderEntry
	seq   int
	gen   map[int]int

	growing     []*slice
	growingByID map[int]*slice

	// Live objects that can be reference targets, and the references to each.
	objs     []int
	objIdx   map[int]int
	incoming map[int][]ref

	live  int
	clock float64
}

func (g *generator) uniform(a, b float64) float64 { return a + (b-a)*g.rng.Float64() }

func (g *generator) pareto(alpha float64) float64 {
	return 1 / math.Pow(1-g.rng.Float64(), 1/alpha)
}

func (g *generator) expo(lambda float64) float64 { return -math.Log(1-g.rng.Float64()) / lambda }

func (g *generator) lognorm(mu, sigma float64) float64 {
	return math.Exp(g.rng.NormFloat64()*sigma + mu)
}

// siteMu draws the log of a site's median size between -site-min and
// -site-max. A skew above 1 favors small sites.
func (g *generator) siteMu() float64 {
	lo, hi := math.Log(g.c.siteMin), math.Log(g.c.siteMax)
	u := g.rng.Float64()
	if g.c.siteSkew != 1 {
		u = math.Pow(u, g.c.siteSkew)
	}
	return lo + (hi-lo)*u
}

func (g *generator) makeSites() {
	var total float64
	for i := 0; i < g.c.sites; i++ {
		g.sites = append(g.sites, site{
			mu:    g.siteMu(),
			sigma: g.uniform(0.05, 0.6),
			short: g.uniform(g.c.shortMin, g.c.shortMax),
			phase: g.rng.Float64() < g.c.phaseSites,
		})
		total += 1 / float64(i+1)
		g.cum = append(g.cum, total)
	}
}

func (g *generator) pickSite() *site {
	r := g.rng.Float64() * g.cum[len(g.cum)-1]
	i := sort.Search(len(g.sites)-1, func(i int) bool { return g.cum[i] > r })
	return &g.sites[i]
}

func (g *generator) drawSize(s *site) int {
	var size float64
	if g.rng.Float64() < g.c.tail {
		size = g.pareto(g.c.sizeAlpha) * 256
	} else {
		size = g.lognorm(s.mu, s.sigma)
	}
	return int(math.Max(8, math.Min(float64(g.c.maxSize), size)))
}

func (g *generator) drawDeath(s *site, phaseEnd float64) float64 {
	if s.phase {
		return phaseEnd
	}
	if g.rng.Float64() < s.short {
		return g.clock + g.expo(1/g.c.shortMean)
	}
	if g.rng.Float64() < g.c.immortal {
		return math.Inf(1)
	}
	return g.clock + g.c.longMin*g.pareto(g.c.lifeAlpha)
}

func (g *generator) newSlice() *slice {
	elem := elemSizes[g.rng.Intn(len(elemSizes))]
	limit := max(2, g.c.maxSize/elem)
	target := int(math.Min(float64(limit), math.Floor(2*g.pareto(g.c.sliceAlpha))))
	return &slice{elem: elem, target: target}
}

func (g *generator) newID() int {
	if len(g.freeIDs) > 0 {
		return heap.Pop(&g.freeIDs).(int)
	}
	g.nextID++
	return g.nextID - 1
}

func (g *generator) setSize(id, v int) {
	if _, ok := g.sizes[id]; !ok {
		g.seq++
		g.born[id] = g.seq
		g.order = append(g.order, orderEntry{id, g.seq})
	}
	g.sizes[id] = v
}

func (g *generator) addObj(id int) {
	g.objIdx[id] = len(g.objs)
	g.objs = append(g.objs, id)
}

func (g *generator) removeObj(id int) {
	i, ok := g.objIdx[id]
	if !ok {
		return
	}
	last := g.objs[len(g.objs)-1]
	g.objs[i] = last
	g.objIdx[last] = i
	g.objs = g.objs[:len(g.objs)-1]
	delete(g.objIdx, id)
}

// link stores references from the new pointer object id to random live
// objects, one per slot, up to the number of slots.
func (g *generator) link(id, size int) {
	if g.c.refs <= 0 {
		return
	}
	n := min(max(1, size/8), int(g.expo(1/g.c.refs)))
	for slot := range n {
		dst := g.objs[g.rng.Intn(len(g.objs))]
		fmt.Fprintf(&g.lines, "r %d %d %d\n", id, slot, dst)
		g.incoming[dst] = append(g.incoming[dst], ref{id, slot, g.gen[id]})
	}
}

func (g *generator) free(id int) {
	if g.c.ptrFrac > 0 {
		g.removeObj(id)
		for _, r := range g.incoming[id] {
			if _, live := g.sizes[r.src]; live && r.src != id && g.gen[r.src] == r.gen {
				fmt.Fprintf(&g.lines, "c %d %d\n", r.src, r.slot)
			}
		}
		delete(g.incoming, id)
	}
	g.live -= g.sizes[id]
	delete(g.sizes, id)
	delete(g.born, id)
	delete(g.growingByID, id)
	fmt.Fprintf(&g.lines, "f %d\n", id)
	if g.c.recycle {
		heap.Push(&g.freeIDs, id)
	}
}

func (g *generator) schedule(id int, death float64) {
	g.gen[id]++
	if !math.IsInf(death, 1) {
		heap.Push(&g.pending, pendingItem{death, id, g.gen[id]})
	}
}

// popPending returns the live id with the earliest scheduled death.
func (g *generator) popPending() (int, bool) {
	for len(g.pending) > 0 {
		it := heap.Pop(&g.pending).(pendingItem)
		if _, ok := g.sizes[it.id]; ok && g.gen[it.id] == it.gen {
			return it.id, true
		}
	}
	return 0, false
}

// freeDead frees every live id whose scheduled death has passed.
func (g *generator) freeDead() {
	for len(g.pending) > 0 {
		it := g.pending[0]
		if _, ok := g.sizes[it.id]; ok && g.gen[it.id] == it.gen && it.death > g.clock {
			return
		}
		heap.Pop(&g.pending)
		if _, ok := g.sizes[it.id]; ok && g.gen[it.id] == it.gen {
			g.free(it.id)
		}
	}
}

func (g *generator) oldest() int {
	for {
		e := g.order[0]
		g.order = g.order[1:]
		if g.born[e.id] == e.seq {
			if _, ok := g.sizes[e.id]; ok {
				return e.id
			}
		}
	}
}

func (g *generator) removeGrowing(sl *slice) {
	for i, s := range g.growing {
		if s == sl {
			g.growing = append(g.growing[:i], g.growing[i+1:]...)
			return
		}
	}
}

func (g *generator) evict() {
	id, ok := g.popPending()
	if !ok {
		id = g.oldest()
		if sl := g.growingByID[id]; sl != nil {
			g.removeGrowing(sl)
		}
	}
	g.free(id)
}

func (g *generator) run() {
	phaseEnd := float64(g.c.phaseLen)
	count := 0
	for count < g.c.n {
		g.freeDead()
		if g.clock >= phaseEnd {
			phaseEnd = g.clock + float64(g.c.phaseLen)
		}
		s := g.pickSite()
		if g.rng.Float64() < g.c.appendFrac {
			var sl *slice
			if len(g.growing) > 0 && g.rng.Float64() < 0.8 {
				i := g.rng.Intn(len(g.growing))
				last := len(g.growing) - 1
				g.growing[i], g.growing[last] = g.growing[last], g.growing[i]
				sl = g.growing[last]
			} else {
				sl = g.newSlice()
				sl.id = g.newID()
				count++
				g.growing = append(g.growing, sl)
				g.growingByID[sl.id] = sl
				g.setSize(sl.id, 0)
				g.gen[sl.id]++
			}
			chunk := int(math.Min(float64(sl.target), 1+math.Floor(g.expo(1/g.c.appendChunk))))
			n := min(sl.target-sl.len, chunk)
			sl.len += n
			bytes := n * sl.elem
			g.sizes[sl.id] += bytes
			g.live += bytes
			fmt.Fprintf(&g.lines, "p %d %d %d\n", sl.id, sl.elem, n)
			g.clock += float64(bytes)
			if sl.len >= sl.target {
				g.removeGrowing(sl)
				delete(g.growingByID, sl.id)
				g.schedule(sl.id, g.drawDeath(s, phaseEnd))
			}
		} else {
			id := g.newID()
			count++
			size := g.drawSize(s)
			g.setSize(id, size)
			g.live += size
			ptr := g.c.ptrFrac > 0 && g.rng.Float64() < g.c.ptrFrac
			op := "a"
			if ptr {
				op = "A"
			}
			fmt.Fprintf(&g.lines, "%s %d %d\n", op, id, size)
			g.clock += float64(size)
			g.schedule(id, g.drawDeath(s, phaseEnd))
			if g.c.ptrFrac > 0 {
				g.addObj(id)
				if ptr {
					g.link(id, size)
				}
			}
		}
		for g.c.liveCap != 0 && g.live > g.c.liveCap && len(g.sizes) > 1 {
			g.evict()
		}
	}

	if !g.c.leak {
		ids := make([]int, 0, len(g.sizes))
		for id := range g.sizes {
			ids = append(ids, id)
		}
		sort.Ints(ids)
		for _, id := range ids {
			g.free(id)
		}
		return
	}
	for {
		id, ok := g.popPending()
		if !ok {
			break
		}
		g.free(id)
	}
}

func main() {
	var c config
	flag.IntVar(&c.n, "n", 100000, "number of objects and slices")
	flag.Int64Var(&c.seed, "seed", 1, "random seed")
	flag.IntVar(&c.sites, "sites", 32, "allocation sites")
	flag.IntVar(&c.maxSize, "max-size", 65536, "largest object size")
	flag.Float64Var(&c.tail, "tail", 0.02, "fraction of sizes drawn from the pareto tail")
	flag.Float64Var(&c.sizeAlpha, "size-alpha", 1.1, "pareto shape of tail sizes")
	flag.Float64Var(&c.shortMin, "short-min", 0.85, "lowest short-lived fraction for a site")
	flag.Float64Var(&c.shortMax, "short-max", 0.99, "highest short-lived fraction for a site")
	flag.Float64Var(&c.shortMean, "short-mean", 2048, "mean short lifetime in bytes")
	flag.Float64Var(&c.longMin, "long-min", 65536, "minimum long lifetime in bytes")
	flag.Float64Var(&c.lifeAlpha, "life-alpha", 1.2, "pareto shape of long lifetimes")
	flag.Float64Var(&c.immortal, "immortal", 0.1, "fraction of long-lived objects that are never freed")
	flag.Float64Var(&c.phaseSites, "phase-sites", 0.15, "fraction of sites freed together at phase ends")
	flag.IntVar(&c.phaseLen, "phase-len", 262144, "phase length in bytes")
	flag.Float64Var(&c.appendFrac, "append-frac", 0.2, "fraction of events that start or extend a slice")
	flag.Float64Var(&c.appendChunk, "append-chunk", 4, "mean elements per append line")
	flag.Float64Var(&c.sliceAlpha, "slice-alpha", 1.3, "pareto shape of final slice lengths")
	flag.IntVar(&c.liveCap, "live-cap", 0, "maximum live bytes, 0 for none. Evicts by earliest death, then oldest object")
	flag.BoolVar(&c.recycle, "recycle", false, "reuse freed ids so the replay tables stay small")
	flag.BoolVar(&c.leak, "leak", false, "leave immortal objects live at the end")
	flag.StringVar(&c.out, "o", "-", "output file, - for stdout")
	flag.Float64Var(&c.siteMin, "site-min", 16, "smallest site median size in bytes")
	flag.Float64Var(&c.siteMax, "site-max", 4096, "largest site median size in bytes")
	flag.Float64Var(&c.siteSkew, "site-skew", 1, "site median skew; above 1 favors small sizes (log-uniform at 1)")
	flag.Float64Var(&c.ptrFrac, "ptr-frac", 0, "fraction of objects that hold pointers")
	flag.Float64Var(&c.refs, "refs", 2, "mean references stored per pointer object")
	flag.Parse()

	g := &generator{
		c:           c,
		rng:         rand.New(rand.NewSource(c.seed)),
		sizes:       map[int]int{},
		born:        map[int]int{},
		gen:         map[int]int{},
		growingByID: map[int]*slice{},
		objIdx:      map[int]int{},
		incoming:    map[int][]ref{},
	}
	g.makeSites()
	g.run()

	w := os.Stdout
	if c.out != "-" {
		f, err := os.Create(c.out)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		w = f
	}
	bw := bufio.NewWriter(w)
	bw.WriteString("n " + strconv.Itoa(g.nextID) + "\n")
	bw.Write(g.lines.Bytes())
	if err := bw.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
