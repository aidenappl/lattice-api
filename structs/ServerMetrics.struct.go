package structs

import "time"

// Metric resolutions (APL-925). 1m rows are written from live samples; 5m and
// 1h are rolled up from the resolution below.
const (
	METRIC_RES_1M = "1m"
	METRIC_RES_5M = "5m"
	METRIC_RES_1H = "1h"
)

// ServerMetricRow is one bucket of server_metrics. Values are averages over
// the bucket's samples, except DiskLatencyMaxMs (the worst sample).
type ServerMetricRow struct {
	Bucket           time.Time `json:"bucket"`
	Samples          int       `json:"samples"`
	CPURunPct        float64   `json:"cpu_run_pct"`
	CPUHypervisorPct float64   `json:"cpu_hypervisor_pct"`
	CPUParentPct     float64   `json:"cpu_parent_pct"`
	CPUWaitNs        float64   `json:"cpu_wait_ns"`
	MemTotalMB       int64     `json:"mem_total_mb"`
	MemAvailableMB   float64   `json:"mem_available_mb"`
	MemCommittedMB   float64   `json:"mem_committed_mb"`
	DiskReadIOPS     float64   `json:"disk_read_iops"`
	DiskWriteIOPS    float64   `json:"disk_write_iops"`
	DiskReadBps      float64   `json:"disk_read_bps"`
	DiskWriteBps     float64   `json:"disk_write_bps"`
	DiskLatencyMs    float64   `json:"disk_latency_ms"`
	DiskLatencyMaxMs float64   `json:"disk_latency_max_ms"`
	NetRxBps         float64   `json:"net_rx_bps"`
	NetTxBps         float64   `json:"net_tx_bps"`
	AgentCPUPct      float64   `json:"agent_cpu_pct"`
	AgentRSSMB       float64   `json:"agent_rss_mb"`
}

// ServerVMMetricRow is one bucket of server_vm_metrics.
type ServerVMMetricRow struct {
	HVID          string    `json:"hv_id"`
	Name          string    `json:"name"`
	Bucket        time.Time `json:"bucket"`
	Samples       int       `json:"samples"`
	CPUGuestPct   float64   `json:"cpu_guest_pct"`
	MemAssignedMB float64   `json:"mem_assigned_mb"`
	MemDemandMB   float64   `json:"mem_demand_mb"`
	MemPressure   float64   `json:"mem_pressure"`
	DiskReadBps   float64   `json:"disk_read_bps"`
	DiskWriteBps  float64   `json:"disk_write_bps"`
	NetRxBps      float64   `json:"net_rx_bps"`
	NetTxBps      float64   `json:"net_tx_bps"`
}

// ServerVolumeMetricRow is one bucket of server_volume_metrics (the last
// sample's sizes; free is the bucket's minimum on rollup).
type ServerVolumeMetricRow struct {
	Path       string    `json:"path"`
	Bucket     time.Time `json:"bucket"`
	TotalBytes int64     `json:"total_bytes"`
	FreeBytes  int64     `json:"free_bytes"`
}

// ServerAlertSnooze silences one alert for one server or worker until Until.
type ServerAlertSnooze struct {
	ID        int       `json:"id"`
	ServerID  *int      `json:"server_id"`
	WorkerID  *int      `json:"worker_id"`
	Event     string    `json:"event"`
	Until     time.Time `json:"until"`
	Reason    *string   `json:"reason"`
	CreatedBy *int      `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}
