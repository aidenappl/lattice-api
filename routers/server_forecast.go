package routers

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

// Forecasts (APL-925): when each volume fills, RAM headroom, and how many
// workers of each size still fit. Pure functions; HandleGetServerForecast
// feeds them stored rows.

// FORECAST_WINDOW is how much history the disk forecast fits a line to.
const FORECAST_WINDOW = 14 * 24 * time.Hour

// forecastMinSpan is the least history a forecast is made from: a line fitted
// to an hour of data says nothing about a month.
const forecastMinSpan = 24 * time.Hour

// WorkerSize is a VM worker size. Shared with VM provisioning (APL-930).
type WorkerSize struct {
	Name     string `json:"name"`
	VCPUs    int    `json:"vcpus"`
	MemoryMB int64  `json:"memory_mb"`
	DiskGB   int64  `json:"disk_gb"`
}

// WorkerSizes are the sizes the New worker form offers.
var WorkerSizes = []WorkerSize{
	{Name: "S", VCPUs: 2, MemoryMB: 4096, DiskGB: 40},
	{Name: "M", VCPUs: 4, MemoryMB: 8192, DiskGB: 80},
	{Name: "L", VCPUs: 8, MemoryMB: 16384, DiskGB: 160},
}

// VolumeForecast is one volume's trend.
type VolumeForecast struct {
	Path         string   `json:"path"`
	TotalBytes   int64    `json:"total_bytes"`
	FreeBytes    int64    `json:"free_bytes"`
	FreePct      float64  `json:"free_pct"`
	BytesPerDay  float64  `json:"bytes_per_day"` // change in USED bytes per day; > 0 is filling
	DaysToFull   *float64 `json:"days_to_full"`  // nil: not filling, or too little history
	HistoryHours float64  `json:"history_hours"`
}

// linearSlope fits y = a + b·x by least squares and returns b. ok is false for
// fewer than two distinct x values.
func linearSlope(xs, ys []float64) (float64, bool) {
	n := float64(len(xs))
	if len(xs) < 2 || len(xs) != len(ys) {
		return 0, false
	}
	var sx, sy, sxx, sxy float64
	for i := range xs {
		sx += xs[i]
		sy += ys[i]
		sxx += xs[i] * xs[i]
		sxy += xs[i] * ys[i]
	}
	den := n*sxx - sx*sx
	if den == 0 {
		return 0, false
	}
	return (n*sxy - sx*sy) / den, true
}

// ForecastVolumes fits used bytes over time for each volume in rows (any
// resolution, any order).
func ForecastVolumes(rows []structs.ServerVolumeMetricRow) []VolumeForecast {
	byPath := map[string][]structs.ServerVolumeMetricRow{}
	for _, r := range rows {
		byPath[r.Path] = append(byPath[r.Path], r)
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]VolumeForecast, 0, len(paths))
	for _, p := range paths {
		rs := byPath[p]
		sort.Slice(rs, func(i, j int) bool { return rs[i].Bucket.Before(rs[j].Bucket) })
		last := rs[len(rs)-1]
		f := VolumeForecast{Path: p, TotalBytes: last.TotalBytes, FreeBytes: last.FreeBytes}
		if last.TotalBytes > 0 {
			f.FreePct = 100 * float64(last.FreeBytes) / float64(last.TotalBytes)
		}
		span := last.Bucket.Sub(rs[0].Bucket)
		f.HistoryHours = span.Hours()
		if span >= forecastMinSpan {
			xs, ys := make([]float64, len(rs)), make([]float64, len(rs))
			for i, r := range rs {
				xs[i] = r.Bucket.Sub(rs[0].Bucket).Hours() / 24
				ys[i] = float64(r.TotalBytes - r.FreeBytes)
			}
			if slope, ok := linearSlope(xs, ys); ok {
				f.BytesPerDay = slope
				if slope > 0 && last.FreeBytes > 0 {
					d := float64(last.FreeBytes) / slope
					f.DaysToFull = &d
				} else if slope > 0 {
					d := 0.0
					f.DaysToFull = &d
				}
			}
		}
		out = append(out, f)
	}
	return out
}

// RAMForecast is memory headroom: what is still allocatable to VMs, and how
// low the host's own available memory got over the window.
type RAMForecast struct {
	AllocatableMB          int64   `json:"allocatable_mb"`
	AvailableMinMB         float64 `json:"available_min_mb"`
	AvailableAvgMB         float64 `json:"available_avg_mb"`
	CommittedTrendMBPerDay float64 `json:"committed_trend_mb_per_day"`
	HistoryHours           float64 `json:"history_hours"`
}

// ForecastRAM summarises host memory rows (any resolution) next to the
// capacity summary's allocatable memory.
func ForecastRAM(allocatableMB int64, rows []structs.ServerMetricRow) RAMForecast {
	f := RAMForecast{AllocatableMB: allocatableMB}
	if len(rows) == 0 {
		return f
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Bucket.Before(rows[j].Bucket) })
	f.AvailableMinMB = math.Inf(1)
	var sum float64
	xs, ys := make([]float64, len(rows)), make([]float64, len(rows))
	for i, r := range rows {
		f.AvailableMinMB = min(f.AvailableMinMB, r.MemAvailableMB)
		sum += r.MemAvailableMB
		xs[i] = r.Bucket.Sub(rows[0].Bucket).Hours() / 24
		ys[i] = r.MemCommittedMB
	}
	f.AvailableAvgMB = sum / float64(len(rows))
	f.HistoryHours = rows[len(rows)-1].Bucket.Sub(rows[0].Bucket).Hours()
	if f.HistoryHours*float64(time.Hour) >= float64(forecastMinSpan) {
		if slope, ok := linearSlope(xs, ys); ok {
			f.CommittedTrendMBPerDay = slope
		}
	}
	return f
}

// WorkerRoom is how many workers of one size still fit.
type WorkerRoom struct {
	Size      WorkerSize `json:"size"`
	Count     int        `json:"count"`
	LimitedBy string     `json:"limited_by"` // cpu | memory | disk
}

// storageFreeBytes is the free space on the volume holding storagePath (the
// longest matching volume path, case-insensitive as on Windows), or -1 when
// unknown.
func storageFreeBytes(storagePath string, vols []VolumeForecast) int64 {
	if storagePath == "" {
		return -1
	}
	sp := strings.ToLower(strings.ReplaceAll(storagePath, "/", `\`))
	best, free := -1, int64(-1)
	for _, v := range vols {
		vp := strings.ToLower(strings.ReplaceAll(v.Path, "/", `\`))
		if vp != "" && strings.HasPrefix(sp, vp) && len(vp) > best {
			best, free = len(vp), v.FreeBytes
		}
	}
	return free
}

// RoomForWorkers counts, per size, the workers that fit in the capacity
// summary's free vCPU and memory, and in the VM storage volume when known.
func RoomForWorkers(sum ServerCapacitySummary, storagePath string, vols []VolumeForecast) []WorkerRoom {
	diskFree := storageFreeBytes(storagePath, vols)
	out := make([]WorkerRoom, 0, len(WorkerSizes))
	for _, s := range WorkerSizes {
		cpu := floorDiv(int64(sum.VCPUFree), int64(s.VCPUs))
		mem := floorDiv(sum.MemoryAllocatableMB, s.MemoryMB)
		n, by := cpu, "cpu"
		if mem < n {
			n, by = mem, "memory"
		}
		if diskFree >= 0 {
			if d := floorDiv(diskFree, s.DiskGB<<30); d < n {
				n, by = d, "disk"
			}
		}
		out = append(out, WorkerRoom{Size: s, Count: int(n), LimitedBy: by})
	}
	return out
}

// floorDiv is a/b rounded down, never below 0.
func floorDiv(a, b int64) int64 {
	if b <= 0 || a <= 0 {
		return 0
	}
	return a / b
}
