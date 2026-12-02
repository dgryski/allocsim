//go:build !tinygo

package replay

import "runtime"

func pauseTotal(m *runtime.MemStats) uint64 { return m.PauseTotalNs }
