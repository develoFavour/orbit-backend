package demo

import (
	"math"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ProcessStats is the small set of container measurements the deployment spike
// needs. Render's free tier does not expose memory or CPU graphs, so the demo
// reads its own process from /proc (Linux) and runtime.MemStats.
type ProcessStats struct {
	RSSBytes       int64   `json:"rss_bytes"`
	CPUSeconds     float64 `json:"cpu_seconds"`
	Goroutines     int     `json:"goroutines"`
	HeapAllocBytes uint64  `json:"heap_alloc_bytes"`
	HeapSysBytes   uint64  `json:"heap_sys_bytes"`
	UptimeSeconds  float64 `json:"uptime_seconds"`
}

func (e *Edge) handleStats(w http.ResponseWriter, _ *http.Request) {
	// uptime is measured from process/edge start; both are created together.
	writeJSON(w, http.StatusOK, readProcessStats(e.started))
}

func readProcessStats(started time.Time) ProcessStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	stats := ProcessStats{
		Goroutines:     runtime.NumGoroutine(),
		HeapAllocBytes: ms.HeapAlloc,
		HeapSysBytes:   ms.HeapSys,
		UptimeSeconds:  math.Round(time.Since(started).Seconds()*100) / 100,
	}
	if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) >= 2 {
			if pages, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				stats.RSSBytes = pages * int64(os.Getpagesize())
			}
		}
	}
	if raw, err := os.ReadFile("/proc/self/stat"); err == nil {
		// The comm field is wrapped in parentheses and may contain spaces, so
		// parse after the last ')'. Field 3 (state) is fields[0]; utime (14)
		// and stime (15) are fields[11] and fields[12]. USER_HZ is 100 on Linux.
		s := string(raw)
		idx := strings.LastIndexByte(s, ')')
		if idx >= 0 && idx+2 < len(s) {
			fields := strings.Fields(s[idx+2:])
			if len(fields) > 12 {
				utime, errU := strconv.ParseFloat(fields[11], 64)
				stime, errS := strconv.ParseFloat(fields[12], 64)
				if errU == nil && errS == nil {
					stats.CPUSeconds = math.Round((utime+stime)/100*1000) / 1000
				}
			}
		}
	}
	return stats
}
