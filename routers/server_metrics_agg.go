package routers

import (
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Minute aggregation of host_metrics (APL-925). lattice-host samples every
// 15 s; each sample is folded into its server's current minute, and a minute
// is handed to the writer once a sample from a later minute arrives or the
// flush loop finds it complete (a host that disconnected mid-minute).

// minuteAcc is one server's in-progress minute.
type minuteAcc struct {
	bucket  time.Time
	n       int
	host    structs.ServerMetricRow // sums, then averaged
	vms     map[string]*structs.ServerVMMetricRow
	volumes map[string]structs.ServerVolumeMetricRow // last sample wins
}

// MinuteBatch is one completed minute for one server.
type MinuteBatch struct {
	ServerID int
	Host     structs.ServerMetricRow
	VMs      []structs.ServerVMMetricRow
	Volumes  []structs.ServerVolumeMetricRow
}

// MetricsAggregator holds every server's current minute.
type MetricsAggregator struct {
	mu  sync.Mutex
	acc map[int]*minuteAcc
}

func NewMetricsAggregator() *MetricsAggregator {
	return &MetricsAggregator{acc: map[int]*minuteAcc{}}
}

// sampleTime is the sample's own timestamp, or now when the host sent none
// or one wildly off (a skewed host clock must not write into the past or
// future).
func sampleTime(m socket.HostMetrics, now time.Time) time.Time {
	ts := m.TS.UTC()
	if ts.IsZero() || ts.Before(now.Add(-5*time.Minute)) || ts.After(now.Add(time.Minute)) {
		return now.UTC()
	}
	return ts
}

// Add folds one sample in. It returns the minute it completed, if any.
func (a *MetricsAggregator) Add(serverID int, m socket.HostMetrics, now time.Time) *MinuteBatch {
	ts := sampleTime(m, now)
	bucket := ts.Truncate(time.Minute)
	a.mu.Lock()
	defer a.mu.Unlock()
	var done *MinuteBatch
	cur := a.acc[serverID]
	if cur != nil && bucket.After(cur.bucket) {
		done = cur.finish(serverID)
		cur = nil
	}
	if cur != nil && bucket.Before(cur.bucket) {
		return nil // late sample for a minute already started past; drop it
	}
	if cur == nil {
		cur = &minuteAcc{bucket: bucket, vms: map[string]*structs.ServerVMMetricRow{}, volumes: map[string]structs.ServerVolumeMetricRow{}}
		a.acc[serverID] = cur
	}
	cur.add(m)
	return done
}

// FlushBefore hands over every minute that ended before cutoff (servers that
// went quiet).
func (a *MetricsAggregator) FlushBefore(cutoff time.Time) []MinuteBatch {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []MinuteBatch
	for id, cur := range a.acc {
		if !cur.bucket.Add(time.Minute).After(cutoff) {
			out = append(out, *cur.finish(id))
			delete(a.acc, id)
		}
	}
	return out
}

// Drop forgets a server's in-progress minute (server deleted).
func (a *MetricsAggregator) Drop(serverID int) {
	a.mu.Lock()
	delete(a.acc, serverID)
	a.mu.Unlock()
}

func (c *minuteAcc) add(m socket.HostMetrics) {
	c.n++
	h := &c.host
	h.CPURunPct += m.CPU.TotalRunPct
	h.CPUHypervisorPct += m.CPU.HypervisorRunPct
	h.CPUParentPct += m.CPU.ParentPct
	h.CPUWaitNs += m.CPU.WaitPerDispatchNs
	if m.Memory.TotalMB > 0 {
		h.MemTotalMB = m.Memory.TotalMB
	}
	h.MemAvailableMB += float64(m.Memory.AvailableMB)
	h.MemCommittedMB += float64(m.Memory.CommittedMB)
	worst := 0.0
	for _, d := range m.Disks {
		h.DiskReadIOPS += d.ReadIOPS
		h.DiskWriteIOPS += d.WriteIOPS
		h.DiskReadBps += d.ReadBps
		h.DiskWriteBps += d.WriteBps
		worst = max(worst, d.ReadLatencyMs, d.WriteLatencyMs)
	}
	h.DiskLatencyMs += worst
	h.DiskLatencyMaxMs = max(h.DiskLatencyMaxMs, worst)
	for _, n := range m.NICs {
		h.NetRxBps += n.RxBps
		h.NetTxBps += n.TxBps
	}
	h.AgentCPUPct += m.Agent.CPUPct
	h.AgentRSSMB += m.Agent.RSSMB

	for _, v := range m.VMs {
		if v.HVID == "" {
			continue
		}
		r := c.vms[v.HVID]
		if r == nil {
			r = &structs.ServerVMMetricRow{HVID: truncate(v.HVID, 64)}
			c.vms[v.HVID] = r
		}
		r.Name = truncate(v.Name, 255)
		r.Samples++
		r.CPUGuestPct += v.CPUGuestPct
		r.MemAssignedMB += float64(v.MemAssignedMB)
		r.MemDemandMB += float64(v.MemDemandMB)
		r.MemPressure += v.MemPressure
		for _, d := range v.Disks {
			r.DiskReadBps += d.ReadBps
			r.DiskWriteBps += d.WriteBps
		}
		for _, n := range v.NICs {
			r.NetRxBps += n.RxBps
			r.NetTxBps += n.TxBps
		}
	}
	for _, vol := range m.Volumes {
		if vol.Path == "" {
			continue
		}
		c.volumes[vol.Path] = structs.ServerVolumeMetricRow{Path: truncate(vol.Path, 255), TotalBytes: vol.TotalBytes, FreeBytes: vol.FreeBytes}
	}
}

// finish turns sums into averages.
func (c *minuteAcc) finish(serverID int) *MinuteBatch {
	n := float64(c.n)
	h := c.host
	h.Bucket, h.Samples = c.bucket, c.n
	if c.n > 0 {
		h.CPURunPct /= n
		h.CPUHypervisorPct /= n
		h.CPUParentPct /= n
		h.CPUWaitNs /= n
		h.MemAvailableMB /= n
		h.MemCommittedMB /= n
		h.DiskReadIOPS /= n
		h.DiskWriteIOPS /= n
		h.DiskReadBps /= n
		h.DiskWriteBps /= n
		h.DiskLatencyMs /= n
		h.NetRxBps /= n
		h.NetTxBps /= n
		h.AgentCPUPct /= n
		h.AgentRSSMB /= n
	}
	b := &MinuteBatch{ServerID: serverID, Host: h}
	for _, r := range c.vms {
		vn := float64(r.Samples)
		row := *r
		row.Bucket = c.bucket
		row.CPUGuestPct /= vn
		row.MemAssignedMB /= vn
		row.MemDemandMB /= vn
		row.MemPressure /= vn
		row.DiskReadBps /= vn
		row.DiskWriteBps /= vn
		row.NetRxBps /= vn
		row.NetTxBps /= vn
		b.VMs = append(b.VMs, row)
	}
	for _, v := range c.volumes {
		v.Bucket = c.bucket
		b.Volumes = append(b.Volumes, v)
	}
	return b
}
