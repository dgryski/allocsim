// Computes allocation size, lifetime, cohort, heap-shape, and pointer
// statistics for an allocsim trace.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"sort"
	"strconv"
	"strings"
)

type allocRec struct {
	size  uint64
	birth uint64
	death uint64
	freed bool
	ptr   bool
	slice bool
	refs  uint32
	site  int
}

type slotState struct {
	recIdx int
	len    int
	cap    int
	live   bool
}

type liveSample struct {
	clock uint64
	live  uint64
}

type summary struct {
	Name             string             `json:"name,omitempty"`
	Events           uint64             `json:"events"`
	Allocs           uint64             `json:"allocs"`
	ObjAllocs        uint64             `json:"obj_allocs"`
	SliceReallocs    uint64             `json:"slice_reallocs"`
	TotalBytes       uint64             `json:"total_bytes"`
	MeanSize         float64            `json:"mean_size"`
	SizeP50          uint64             `json:"size_p50"`
	SizeP90          uint64             `json:"size_p90"`
	SizeP99          uint64             `json:"size_p99"`
	MaxSize          uint64             `json:"max_size"`
	CountUnder       map[string]float64 `json:"count_share_pct"`
	BytesUnder       map[string]float64 `json:"bytes_share_pct"`
	DistinctSizes    int                `json:"distinct_sizes"`
	Top1SizePct      float64            `json:"top1_size_pct"`
	Top2SizePct      float64            `json:"top2_size_pct"`
	Top10SizePct     float64            `json:"top10_size_pct"`
	SizesFor90Pct    int                `json:"sizes_for_90pct"`
	SizesFor99Pct    int                `json:"sizes_for_99pct"`
	HasSites         bool               `json:"has_sites"`
	ActiveSites      int                `json:"active_sites,omitempty"`
	SingleSizeSites  float64            `json:"single_size_sites_pct,omitempty"`
	SingleSiteAllocs float64            `json:"single_site_allocs_pct,omitempty"`
	MedianSizesSite  int                `json:"median_sizes_per_site,omitempty"`
	SurvCountPct     map[string]float64 `json:"survival_count_pct"`
	SurvBytesPct     map[string]float64 `json:"survival_bytes_pct"`
	LifeBytesP50     uint64             `json:"lifetime_p50_bytes"`
	LifeBytesP90     uint64             `json:"lifetime_p90_bytes"`
	CohortBatch4Pct  float64            `json:"cohort_batch4_pct"`
	CohortBatch16Pct float64            `json:"cohort_batch16_pct"`
	NeighborZeroPct  float64            `json:"neighbor_same_clock_pct"`
	NeighborP50Bytes uint64             `json:"neighbor_both_free_p50_bytes"`
	NeighborP90Bytes uint64             `json:"neighbor_both_free_p90_bytes"`
	PeakLive         uint64             `json:"peak_live_bytes"`
	MeanLive         float64            `json:"mean_live_bytes"`
	EndLive          uint64             `json:"end_live_bytes"`
	AllocToPeak      float64            `json:"alloc_to_peak_ratio"`
	EndToPeak        float64            `json:"end_to_peak_ratio"`
	SecondHalfGrowth float64            `json:"second_half_growth_vs_peak"`
	PlateauCV        float64            `json:"plateau_cv_25_100"`
	HeapDeciles      [10]uint64         `json:"heap_deciles_bytes"`
	Shape            string             `json:"heap_shape"`
	PtrObjCountPct   float64            `json:"ptr_allocs_pct"`
	PtrObjBytesPct   float64            `json:"ptr_bytes_pct"`
	RefEvents        uint64             `json:"ref_events"`
	RefsPerPtrObj    float64            `json:"refs_per_ptr_obj"`
	RefsPerAlloc     float64            `json:"refs_per_alloc"`
	PtrSlotBytesPct  float64            `json:"ref_bytes_share_pct"`
	RefNewToOldPct   float64            `json:"ref_new_to_old_pct"`
	RefOldToNewPct   float64            `json:"ref_old_to_new_pct"`
	RefTargetUnder64 float64            `json:"ref_target_age_le_64kb_pct"`
	RefTargetOver256 float64            `json:"ref_target_age_ge_256kb_pct"`
	RefMeanRank      float64            `json:"ref_target_mean_rel_rank"`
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

func loadSites(path string) ([]int, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t == "" {
			continue
		}
		v, err := strconv.Atoi(t)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

func analyze(rd io.Reader, growth string, sites []int, name string) (summary, error) {
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var (
		slots       []slotState
		recs        []allocRec
		liveObjs    []int
		liveObjPos  map[int]int
		clock       uint64
		live        uint64
		peakLive    uint64
		liveArea    float64
		events      uint64
		objSeq      int
		samples     []liveSample
		sampleEvery uint64 = 4096
		nextSample  uint64
		refEvents   uint64
		refNewOld   uint64
		refOldNew   uint64
		refAgeLe64  uint64
		refAgeGe256 uint64
		refRankSum  float64
		refRanked   uint64
	)
	liveObjPos = map[int]int{}

	addLive := func(recIdx int) {
		liveObjPos[recIdx] = len(liveObjs)
		liveObjs = append(liveObjs, recIdx)
	}
	removeLive := func(recIdx int) {
		pos, ok := liveObjPos[recIdx]
		if !ok {
			return
		}
		last := liveObjs[len(liveObjs)-1]
		liveObjs[pos] = last
		liveObjPos[last] = pos
		liveObjs = liveObjs[:len(liveObjs)-1]
		delete(liveObjPos, recIdx)
	}

	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 {
			continue
		}
		op := fields[0]
		if op == "n" {
			n, err := strconv.Atoi(fields[1])
			if err != nil || n < 0 {
				return summary{}, fmt.Errorf("bad header: %q", sc.Text())
			}
			slots = make([]slotState, n)
			continue
		}
		events++
		switch op {
		case "a", "A":
			id, _ := strconv.Atoi(fields[1])
			sz, _ := strconv.ParseUint(fields[2], 10, 64)
			if id >= len(slots) {
				grow := make([]slotState, id+1-len(slots))
				slots = append(slots, grow...)
			}
			if slots[id].live {
				old := &recs[slots[id].recIdx]
				old.death = clock
				old.freed = true
				live -= old.size
				removeLive(slots[id].recIdx)
			}
			liveArea += float64(live) * float64(sz)
			clock += sz
			live += sz
			if live > peakLive {
				peakLive = live
			}
			site := -1
			if objSeq < len(sites) {
				site = sites[objSeq]
			}
			objSeq++
			idx := len(recs)
			recs = append(recs, allocRec{
				size:  sz,
				birth: clock,
				ptr:   op == "A",
				site:  site,
			})
			slots[id] = slotState{recIdx: idx, live: true}
			addLive(idx)
			if clock >= nextSample {
				samples = append(samples, liveSample{clock: clock, live: live})
				nextSample = clock + sampleEvery
			}
		case "p":
			id, _ := strconv.Atoi(fields[1])
			elem, _ := strconv.Atoi(fields[2])
			cnt, _ := strconv.Atoi(fields[3])
			if id >= len(slots) {
				grow := make([]slotState, id+1-len(slots))
				slots = append(slots, grow...)
			}
			sl := &slots[id]
			first := !sl.live
			site := -1
			if first {
				if objSeq < len(sites) {
					site = sites[objSeq]
				}
				objSeq++
			} else {
				site = recs[sl.recIdx].site
			}
			newLen := sl.len + cnt
			if newLen > sl.cap {
				if sl.live {
					old := &recs[sl.recIdx]
					old.death = clock
					old.freed = true
					live -= old.size
					removeLive(sl.recIdx)
				}
				newCap := growCap(growth, newLen, sl.cap)
				sz := uint64(newCap * elem)
				liveArea += float64(live) * float64(sz)
				clock += sz
				live += sz
				if live > peakLive {
					peakLive = live
				}
				idx := len(recs)
				recs = append(recs, allocRec{
					size:  sz,
					birth: clock,
					slice: true,
					site:  site,
				})
				sl.recIdx = idx
				sl.cap = newCap
				sl.live = true
				addLive(idx)
				if clock >= nextSample {
					samples = append(samples, liveSample{clock: clock, live: live})
					nextSample = clock + sampleEvery
				}
			}
			sl.len = newLen
		case "r":
			srcID, _ := strconv.Atoi(fields[1])
			dstID, _ := strconv.Atoi(fields[3])
			refEvents++
			if srcID < len(slots) && slots[srcID].live {
				srcIdx := slots[srcID].recIdx
				recs[srcIdx].refs++
				if dstID < len(slots) && slots[dstID].live {
					dstIdx := slots[dstID].recIdx
					sb := recs[srcIdx].birth
					db := recs[dstIdx].birth
					if sb > db {
						refNewOld++
					} else if sb < db {
						refOldNew++
					}
					age := clock - db
					if age <= 64*1024 {
						refAgeLe64++
					}
					if age >= 256*1024 {
						refAgeGe256++
					}
					// Approximate relative birth rank among currently live objects
					// via birth clock normalized to [0, clock].
					if clock > 0 {
						refRankSum += float64(db) / float64(clock)
						refRanked++
					}
				}
			}
		case "c":
		case "f":
			id, _ := strconv.Atoi(fields[1])
			if id < len(slots) && slots[id].live {
				r := &recs[slots[id].recIdx]
				r.death = clock
				r.freed = true
				live -= r.size
				removeLive(slots[id].recIdx)
				slots[id] = slotState{}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return summary{}, err
	}
	if len(recs) == 0 {
		return summary{}, fmt.Errorf("empty trace")
	}

	var s summary
	s.Name = name
	s.Events = events
	s.Allocs = uint64(len(recs))
	s.TotalBytes = clock
	s.PeakLive = peakLive
	if clock > 0 {
		s.MeanLive = liveArea / float64(clock)
	}
	if peakLive > 0 {
		s.AllocToPeak = float64(clock) / float64(peakLive)
	}

	// EndLive is live bytes right after the final allocation, before trailing cleanup frees.
	var endLive uint64
	for i := range recs {
		if !recs[i].freed || recs[i].death == clock {
			if recs[i].birth <= clock {
				// Exclude intermediate slice buffers overwritten at the exact final clock.
				if !recs[i].freed {
					endLive += recs[i].size
				}
			}
		}
	}
	// Reconstruct exact live bytes at the moment the final allocation finished:
	// an object was live right after the final allocation iff it was never freed
	// or its free happened at death == clock AFTER the final allocation.
	endLive = 0
	lastAllocIdx := len(recs) - 1
	for i := range recs {
		if !recs[i].freed || (recs[i].death == clock && i <= lastAllocIdx) {
			// If a slice reallocated on the very last allocation, its previous buffer
			// had death == clock - recs[lastAllocIdx].size < clock, so death == clock
			// holds only for frees emitted after the last allocation.
			endLive += recs[i].size
		}
	}
	s.EndLive = endLive
	if peakLive > 0 {
		s.EndToPeak = float64(endLive) / float64(peakLive)
	}
	samples = append(samples, liveSample{clock: clock, live: endLive})

	// Size distribution.
	sizes := make([]uint64, len(recs))
	sizeCounts := map[uint64]uint64{}
	var ptrCount, ptrBytes uint64
	var sliceReallocs uint64
	for i, r := range recs {
		sizes[i] = r.size
		sizeCounts[r.size]++
		if r.ptr {
			ptrCount++
			ptrBytes += r.size
		}
		if r.slice {
			sliceReallocs++
		}
	}
	s.SliceReallocs = sliceReallocs
	s.ObjAllocs = s.Allocs - sliceReallocs
	sort.Slice(sizes, func(i, j int) bool { return sizes[i] < sizes[j] })

	s.MeanSize = float64(clock) / float64(len(recs))
	s.SizeP50 = sizes[len(sizes)*50/100]
	s.SizeP90 = sizes[len(sizes)*90/100]
	s.SizeP99 = sizes[len(sizes)*99/100]
	s.MaxSize = sizes[len(sizes)-1]

	s.CountUnder = map[string]float64{}
	s.BytesUnder = map[string]float64{}
	var cLt16, bLt16 uint64
	thresh := []struct {
		label string
		lim   uint64
		over  bool
	}{
		{"<=16B", 16, false},
		{"<=32B", 32, false},
		{"<=64B", 64, false},
		{"<=128B", 128, false},
		{"<=256B", 256, false},
		{">1KB", 1024, true},
		{">4KB", 4096, true},
		{">32KB", 32768, true},
	}
	counts := make([]uint64, len(thresh))
	bytesArr := make([]uint64, len(thresh))
	for _, r := range recs {
		if r.size < 16 {
			cLt16++
			bLt16 += r.size
		}
		for k, t := range thresh {
			if (!t.over && r.size <= t.lim) || (t.over && r.size > t.lim) {
				counts[k]++
				bytesArr[k] += r.size
			}
		}
	}
	s.CountUnder["<16B"] = 100 * float64(cLt16) / float64(len(recs))
	s.BytesUnder["<16B"] = 100 * float64(bLt16) / float64(clock)
	for k, t := range thresh {
		s.CountUnder[t.label] = 100 * float64(counts[k]) / float64(len(recs))
		s.BytesUnder[t.label] = 100 * float64(bytesArr[k]) / float64(clock)
	}

	// Distinct sizes and concentration.
	s.DistinctSizes = len(sizeCounts)
	freq := make([]uint64, 0, len(sizeCounts))
	for _, cnt := range sizeCounts {
		freq = append(freq, cnt)
	}
	sort.Slice(freq, func(i, j int) bool { return freq[i] > freq[j] })
	var cum uint64
	for i, cnt := range freq {
		cum += cnt
		if i == 0 {
			s.Top1SizePct = 100 * float64(cum) / float64(len(recs))
		}
		if i == 1 || (i == 0 && len(freq) == 1) {
			s.Top2SizePct = 100 * float64(cum) / float64(len(recs))
		}
		if i == 9 || i == len(freq)-1 && i < 9 {
			s.Top10SizePct = 100 * float64(cum) / float64(len(recs))
		}
		if s.SizesFor90Pct == 0 && float64(cum) >= 0.90*float64(len(recs)) {
			s.SizesFor90Pct = i + 1
		}
		if s.SizesFor99Pct == 0 && float64(cum) >= 0.99*float64(len(recs)) {
			s.SizesFor99Pct = i + 1
		}
	}

	// Per-site distinct sizes when site annotations are provided.
	siteSizes := map[int]map[uint64]int{}
	siteTotals := map[int]int{}
	for _, r := range recs {
		if r.site < 0 {
			continue
		}
		m := siteSizes[r.site]
		if m == nil {
			m = map[uint64]int{}
			siteSizes[r.site] = m
		}
		m[r.size]++
		siteTotals[r.site]++
	}
	if len(siteSizes) > 0 {
		s.HasSites = true
		s.ActiveSites = len(siteSizes)
		var singleSites, singleAllocs, totalSiteAllocs int
		perSite := make([]int, 0, len(siteSizes))
		for st, m := range siteSizes {
			perSite = append(perSite, len(m))
			totalSiteAllocs += siteTotals[st]
			if len(m) == 1 {
				singleSites++
				singleAllocs += siteTotals[st]
			}
		}
		sort.Ints(perSite)
		s.SingleSizeSites = 100 * float64(singleSites) / float64(len(siteSizes))
		s.SingleSiteAllocs = 100 * float64(singleAllocs) / float64(totalSiteAllocs)
		s.MedianSizesSite = perSite[len(perSite)/2]
	}

	// Uncensored nursery/window survival in bytes allocated.
	windows := []struct {
		label string
		bytes uint64
	}{
		{"32KB", 32 * 1024},
		{"256KB", 256 * 1024},
		{"1MB", 1024 * 1024},
		{"4MB", 4 * 1024 * 1024},
		{"16MB", 16 * 1024 * 1024},
	}
	s.SurvCountPct = map[string]float64{}
	s.SurvBytesPct = map[string]float64{}
	for _, w := range windows {
		var eligC, survC, eligB, survB uint64
		for _, r := range recs {
			if r.birth+w.bytes >= clock {
				continue
			}
			eligC++
			eligB += r.size
			if !r.freed || r.death-r.birth > w.bytes {
				survC++
				survB += r.size
			}
		}
		if eligC > 0 {
			s.SurvCountPct[w.label] = 100 * float64(survC) / float64(eligC)
			s.SurvBytesPct[w.label] = 100 * float64(survB) / float64(eligB)
		} else {
			s.SurvCountPct[w.label] = -1
			s.SurvBytesPct[w.label] = -1
		}
	}

	// Lifetime quantiles over allocations born in the first half of the trace.
	var lifes []uint64
	halfClock := clock / 2
	for _, r := range recs {
		if r.birth <= halfClock {
			life := clock - r.birth
			if r.freed && r.death < clock {
				life = r.death - r.birth
			}
			lifes = append(lifes, life)
		}
	}
	if len(lifes) > 0 {
		sort.Slice(lifes, func(i, j int) bool { return lifes[i] < lifes[j] })
		s.LifeBytesP50 = lifes[len(lifes)*50/100]
		s.LifeBytesP90 = lifes[len(lifes)*90/100]
	}

	// Cohorts: mid-run free batch sizes and Johnstone-Wilson neighbor-death delay.
	deathBatches := map[uint64]int{}
	var midRunFreed int
	for _, r := range recs {
		if r.freed && r.death < clock {
			deathBatches[r.death]++
			midRunFreed++
		}
	}
	if midRunFreed > 0 {
		var b4, b16 int
		for _, r := range recs {
			if r.freed && r.death < clock {
				cnt := deathBatches[r.death]
				if cnt >= 4 {
					b4++
				}
				if cnt >= 16 {
					b16++
				}
			}
		}
		s.CohortBatch4Pct = 100 * float64(b4) / float64(midRunFreed)
		s.CohortBatch16Pct = 100 * float64(b16) / float64(midRunFreed)
	}

	var neighDelays []uint64
	var neighZero int
	for i := 1; i+1 < len(recs); i++ {
		a, b, c := recs[i-1], recs[i], recs[i+1]
		if !b.freed || b.death >= clock || !a.freed || a.death >= clock || !c.freed || c.death >= clock {
			continue
		}
		bothFree := max(a.death, c.death)
		var delay uint64
		if bothFree > b.death {
			delay = bothFree - b.death
		}
		if delay == 0 {
			neighZero++
		}
		neighDelays = append(neighDelays, delay)
	}
	if len(neighDelays) > 0 {
		sort.Slice(neighDelays, func(i, j int) bool { return neighDelays[i] < neighDelays[j] })
		s.NeighborZeroPct = 100 * float64(neighZero) / float64(len(neighDelays))
		s.NeighborP50Bytes = neighDelays[len(neighDelays)*50/100]
		s.NeighborP90Bytes = neighDelays[len(neighDelays)*90/100]
	}

	// Heap deciles and shape.
	for d := 0; d < 10; d++ {
		target := clock * uint64(d+1) / 10
		idx := sort.Search(len(samples), func(i int) bool { return samples[i].clock >= target })
		if idx >= len(samples) {
			idx = len(samples) - 1
		}
		s.HeapDeciles[d] = samples[idx].live
	}
	if peakLive > 0 {
		s.SecondHalfGrowth = (float64(s.HeapDeciles[9]) - float64(s.HeapDeciles[4])) / float64(peakLive)
	}
	var pMean, pM2 float64
	pN := 0.0
	for d := 2; d < 10; d++ {
		pN++
		x := float64(s.HeapDeciles[d])
		delta := x - pMean
		pMean += delta / pN
		pM2 += delta * (x - pMean)
	}
	if pMean > 0 && pN > 1 {
		s.PlateauCV = math.Sqrt(pM2/pN) / pMean
	}
	switch {
	case s.SecondHalfGrowth > 0.25 && s.EndToPeak > 0.85:
		s.Shape = "ramp"
	case s.PeakLive > 0 && float64(s.PeakLive)/max(1, s.MeanLive) >= 1.5 && s.PlateauCV >= 0.18:
		s.Shape = "peaks"
	case math.Abs(s.SecondHalfGrowth) <= 0.20 && s.PlateauCV < 0.20:
		s.Shape = "plateau"
	default:
		s.Shape = "mixed-phases"
	}

	// Pointer statistics.
	s.PtrObjCountPct = 100 * float64(ptrCount) / float64(len(recs))
	s.PtrObjBytesPct = 100 * float64(ptrBytes) / float64(clock)
	s.RefEvents = refEvents
	if ptrCount > 0 {
		s.RefsPerPtrObj = float64(refEvents) / float64(ptrCount)
	}
	s.RefsPerAlloc = float64(refEvents) / float64(len(recs))
	s.PtrSlotBytesPct = 100 * float64(refEvents*8) / float64(clock)
	if refNewOld+refOldNew > 0 {
		tot := float64(refNewOld + refOldNew)
		s.RefNewToOldPct = 100 * float64(refNewOld) / tot
		s.RefOldToNewPct = 100 * float64(refOldNew) / tot
	}
	if refEvents > 0 {
		s.RefTargetUnder64 = 100 * float64(refAgeLe64) / float64(refEvents)
		s.RefTargetOver256 = 100 * float64(refAgeGe256) / float64(refEvents)
	}
	if refRanked > 0 {
		s.RefMeanRank = refRankSum / float64(refRanked)
	}

	return s, nil
}

func fmtSurv(v float64) string {
	if v < 0 {
		return "n/a (short trace)"
	}
	return fmt.Sprintf("%.2f%%", v)
}

func printSummary(s summary) {
	if s.Name != "" {
		fmt.Printf("=== %s ===\n", s.Name)
	}
	fmt.Printf("events=%d allocs=%d (objs=%d slice_reallocs=%d) total_bytes=%d (%.2f MiB)\n",
		s.Events, s.Allocs, s.ObjAllocs, s.SliceReallocs, s.TotalBytes, float64(s.TotalBytes)/(1024*1024))
	fmt.Printf("sizes: mean=%.1fB p50=%dB p90=%dB p99=%dB max=%dB\n",
		s.MeanSize, s.SizeP50, s.SizeP90, s.SizeP99, s.MaxSize)
	order := []string{"<16B", "<=16B", "<=32B", "<=64B", "<=128B", "<=256B", ">1KB", ">4KB", ">32KB"}
	fmt.Printf("  by count:")
	for _, k := range order {
		fmt.Printf(" %s=%.1f%%", k, s.CountUnder[k])
	}
	fmt.Println()
	fmt.Printf("  by bytes:")
	for _, k := range order {
		fmt.Printf(" %s=%.1f%%", k, s.BytesUnder[k])
	}
	fmt.Println()
	fmt.Printf("distinct_sizes=%d top1=%.1f%% top2=%.1f%% top10=%.1f%% sizes_for_90%%=%d sizes_for_99%%=%d\n",
		s.DistinctSizes, s.Top1SizePct, s.Top2SizePct, s.Top10SizePct, s.SizesFor90Pct, s.SizesFor99Pct)
	if s.HasSites {
		fmt.Printf("sites: active=%d single_size_sites=%.1f%% single_site_allocs=%.1f%% median_sizes_per_site=%d\n",
			s.ActiveSites, s.SingleSizeSites, s.SingleSiteAllocs, s.MedianSizesSite)
	}
	fmt.Printf("lifetimes: p50=%dB p90=%dB\n", s.LifeBytesP50, s.LifeBytesP90)
	winOrder := []string{"32KB", "256KB", "1MB", "4MB", "16MB"}
	fmt.Printf("  survival (count):")
	for _, w := range winOrder {
		fmt.Printf(" %s=%s", w, fmtSurv(s.SurvCountPct[w]))
	}
	fmt.Println()
	fmt.Printf("  survival (bytes):")
	for _, w := range winOrder {
		fmt.Printf(" %s=%s", w, fmtSurv(s.SurvBytesPct[w]))
	}
	fmt.Println()
	fmt.Printf("cohorts: batch>=4=%.1f%% batch>=16=%.1f%% neighbor_same_clock=%.1f%% neighbor_p50=%dB neighbor_p90=%dB\n",
		s.CohortBatch4Pct, s.CohortBatch16Pct, s.NeighborZeroPct, s.NeighborP50Bytes, s.NeighborP90Bytes)
	fmt.Printf("heap: shape=%s peak_live=%d (%.2f MiB) mean_live=%.0f end_live=%d alloc/peak=%.1fx end/peak=%.2f 2nd_half_growth=%+.2f plateau_cv=%.2f\n",
		s.Shape, s.PeakLive, float64(s.PeakLive)/(1024*1024), s.MeanLive, s.EndLive,
		s.AllocToPeak, s.EndToPeak, s.SecondHalfGrowth, s.PlateauCV)
	fmt.Printf("  deciles (10..100%%):")
	for _, v := range s.HeapDeciles {
		fmt.Printf(" %dK", v/1024)
	}
	fmt.Println()
	fmt.Printf("pointers: ptr_allocs=%.1f%% ptr_bytes=%.1f%% refs=%d refs/ptr_obj=%.2f refs/alloc=%.2f ref_slot_bytes=%.1f%%\n",
		s.PtrObjCountPct, s.PtrObjBytesPct, s.RefEvents, s.RefsPerPtrObj, s.RefsPerAlloc, s.PtrSlotBytesPct)
	if s.RefEvents > 0 {
		fmt.Printf("  ref_targets: new->old=%.1f%% old->new=%.1f%% age<=64KB=%.1f%% age>=256KB=%.1f%% mean_birth_quantile=%.2f\n",
			s.RefNewToOldPct, s.RefOldToNewPct, s.RefTargetUnder64, s.RefTargetOver256, s.RefMeanRank)
	}
}

func main() {
	growth := flag.String("growth", "pow2", "slice growth policy for p events: pow2, 1.25, 1.5 or go")
	sitesFile := flag.String("sites", "", "optional per-object site id file")
	jsonOut := flag.Bool("json", false, "emit JSON instead of text")
	name := flag.String("name", "", "optional label for trace")
	flag.Parse()

	sites, err := loadSites(*sitesFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	paths := flag.Args()
	if len(paths) == 0 {
		paths = []string{"-"}
	}

	var results []summary
	for _, p := range paths {
		rd := io.Reader(os.Stdin)
		lbl := *name
		if p != "-" {
			f, err := os.Open(p)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			rd = f
			if lbl == "" {
				lbl = p
			}
			s, err := analyze(rd, *growth, sites, lbl)
			f.Close()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			results = append(results, s)
		} else {
			s, err := analyze(rd, *growth, sites, lbl)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			results = append(results, s)
		}
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(results); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	for i, s := range results {
		if i > 0 {
			fmt.Println()
		}
		printSummary(s)
	}
}
