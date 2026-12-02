//go:build tinygo

package replay

import "runtime"

// TinyGo's MemStats has no PauseTotalNs.
func pauseTotal(m *runtime.MemStats) uint64 { return 0 }
