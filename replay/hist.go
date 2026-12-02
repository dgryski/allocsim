package replay

import "math/bits"

// Linear-log bucketing, the same as BinOf in github.com/dgryski/go-linlog,
// copied here so the tinygo module does not depend on it. Values below 2^6 ns
// get 8 ns bins, and each power of two above that gets 2^3 bins (12.5% wide).
const (
	histLinear = 6
	histSubbin = 3
	histBins   = 320 // up to about 2^41 ns
)

// hist is a histogram of nanoseconds. It does not allocate, so a runtime hook
// can use it.
type hist struct {
	count [histBins]uint64
	edge  [histBins]uint64 // upper edge of each bin, set when it is first used
	n     uint64
	max   uint64
	sum   uint64
}

func binOf(v uint64) (rounded uint64, bin int) {
	nBits := uint64(bits.Len64(v|1<<histLinear)) - 1
	shift := nBits - histSubbin
	mask := uint64(1)<<shift - 1
	round := v + mask
	return round &^ mask, int((nBits-histLinear)<<histSubbin + round>>shift)
}

func (h *hist) add(v uint64) {
	if v > 1<<62 {
		v = 1 << 62
	}
	r, b := binOf(v)
	if b >= histBins {
		b, r = histBins-1, v
	}
	h.count[b]++
	if h.edge[b] < r {
		h.edge[b] = r
	}
	h.n++
	h.sum += v
	if v > h.max {
		h.max = v
	}
}

// quantile returns the upper edge of the bin holding quantile q/1000.
func (h *hist) quantile(q uint64) uint64 {
	want := (h.n*q + 999) / 1000
	var seen uint64
	for b, c := range h.count {
		seen += c
		if c != 0 && seen >= want {
			return h.edge[b]
		}
	}
	return h.max
}

func (h *hist) print(name string) {
	if h.n == 0 {
		println("lat", name, "n= 0")
		return
	}
	print("lat ", name, " n=", h.n, " mean=", h.sum/h.n, " p50<=", h.quantile(500), " p90<=", h.quantile(900),
		" p99<=", h.quantile(990), " p999<=", h.quantile(999), " max=", h.max)
	println()
	print("hist ", name)
	for b, c := range h.count {
		if c != 0 {
			print(" ", h.edge[b], ":", c)
		}
	}
	println()
}
