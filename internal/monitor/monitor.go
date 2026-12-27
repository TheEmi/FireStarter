// Package monitor samples host and per-VM resource usage from /proc and /sys
// and keeps a short in-memory history for the dashboard.
package monitor

import (
	"bufio"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	Interval = 5 * time.Second
	History  = 720 // 1 hour at 5s
)

type HostSample struct {
	T          int64   `json:"t"`   // unix ms
	CPU        float64 `json:"cpu"` // percent of all cores
	MemUsed    uint64  `json:"mem_used"`
	MemTotal   uint64  `json:"mem_total"`
	DiskUsed   uint64  `json:"disk_used"`
	DiskTotal  uint64  `json:"disk_total"`
	Load1      float64 `json:"load1"`
	NetRx      float64 `json:"net_rx"` // bytes/s across physical interfaces
	NetTx      float64 `json:"net_tx"`
	VMs        int     `json:"vms"`
	VMMemAlloc uint64  `json:"vm_mem_alloc"` // memory assigned to running VMs
}

type VMSample struct {
	T     int64   `json:"t"`
	CPU   float64 `json:"cpu"` // percent of one core
	RSS   uint64  `json:"rss"`
	NetRx float64 `json:"net_rx"` // bytes/s, guest perspective
	NetTx float64 `json:"net_tx"`
}

type HostInfo struct {
	Hostname string `json:"hostname"`
	Kernel   string `json:"kernel"`
	CPUs     int    `json:"cpus"`
	CPUModel string `json:"cpu_model"`
	KVM      bool   `json:"kvm"`
	Uptime   int64  `json:"uptime"`
}

// Target describes a running VM to sample.
type Target struct {
	AppID    string
	PID      int
	Tap      string
	MemoryMB int
}

type Monitor struct {
	dataDir string
	targets func() []Target

	mu   sync.RWMutex
	host []HostSample
	vms  map[string][]VMSample

	prevCPUIdle, prevCPUTotal uint64
	prevNet                   [2]uint64
	prevProc                  map[string]procPrev
	prevT                     time.Time
}

type procPrev struct {
	ticks  uint64
	rx, tx uint64
}

func New(dataDir string, targets func() []Target) *Monitor {
	return &Monitor{dataDir: dataDir, targets: targets, vms: map[string][]VMSample{}, prevProc: map[string]procPrev{}}
}

func (m *Monitor) Run(stop <-chan struct{}) {
	m.sample()
	t := time.NewTicker(Interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			m.sample()
		}
	}
}

func (m *Monitor) Host(since int64) []HostSample {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]HostSample, 0, len(m.host))
	for _, s := range m.host {
		if s.T > since {
			out = append(out, s)
		}
	}
	return out
}

func (m *Monitor) VM(appID string, since int64) []VMSample {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []VMSample{}
	for _, s := range m.vms[appID] {
		if s.T > since {
			out = append(out, s)
		}
	}
	return out
}

func (m *Monitor) LatestVMs() map[string]VMSample {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]VMSample{}
	for id, h := range m.vms {
		if len(h) > 0 {
			out[id] = h[len(h)-1]
		}
	}
	return out
}

func appendCapped[T any](s []T, v T) []T {
	s = append(s, v)
	if len(s) > History {
		s = s[len(s)-History:]
	}
	return s
}

func (m *Monitor) sample() {
	now := time.Now()
	dt := now.Sub(m.prevT).Seconds()
	first := m.prevT.IsZero()
	m.prevT = now
	hs := HostSample{T: now.UnixMilli()}

	idle, total := cpuTimes()
	if !first && total > m.prevCPUTotal {
		dTotal := float64(total - m.prevCPUTotal)
		hs.CPU = 100 * (dTotal - float64(idle-m.prevCPUIdle)) / dTotal
	}
	m.prevCPUIdle, m.prevCPUTotal = idle, total

	mi := memInfo()
	hs.MemTotal = mi["MemTotal"]
	hs.MemUsed = mi["MemTotal"] - mi["MemAvailable"]

	var st syscall.Statfs_t
	if syscall.Statfs(m.dataDir, &st) == nil {
		hs.DiskTotal = st.Blocks * uint64(st.Bsize)
		hs.DiskUsed = (st.Blocks - st.Bfree) * uint64(st.Bsize)
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(raw))
		if len(f) > 0 {
			hs.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	rx, tx := physNet()
	if !first && dt > 0 {
		hs.NetRx = float64(rx-m.prevNet[0]) / dt
		hs.NetTx = float64(tx-m.prevNet[1]) / dt
	}
	m.prevNet = [2]uint64{rx, tx}

	targets := m.targets()
	hs.VMs = len(targets)
	clk := float64(100) // USER_HZ on Linux
	seen := map[string]bool{}
	vmSamples := map[string]VMSample{}
	for _, t := range targets {
		seen[t.AppID] = true
		hs.VMMemAlloc += uint64(t.MemoryMB) << 20
		ticks, rss := procStat(t.PID)
		vrx := sysNetStat(t.Tap, "tx_bytes") // host tap tx = guest rx
		vtx := sysNetStat(t.Tap, "rx_bytes")
		vs := VMSample{T: hs.T, RSS: rss}
		if p, ok := m.prevProc[t.AppID]; ok && dt > 0 && ticks >= p.ticks {
			vs.CPU = 100 * float64(ticks-p.ticks) / clk / dt
			if vrx >= p.rx {
				vs.NetRx = float64(vrx-p.rx) / dt
			}
			if vtx >= p.tx {
				vs.NetTx = float64(vtx-p.tx) / dt
			}
		}
		m.prevProc[t.AppID] = procPrev{ticks, vrx, vtx}
		vmSamples[t.AppID] = vs
	}
	for id := range m.prevProc {
		if !seen[id] {
			delete(m.prevProc, id)
		}
	}

	m.mu.Lock()
	m.host = appendCapped(m.host, hs)
	for id, vs := range vmSamples {
		m.vms[id] = appendCapped(m.vms[id], vs)
	}
	m.mu.Unlock()
}

func (m *Monitor) Forget(appID string) {
	m.mu.Lock()
	delete(m.vms, appID)
	m.mu.Unlock()
}

func cpuTimes() (idle, total uint64) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if sc.Scan() {
		fields := strings.Fields(sc.Text())
		for i, v := range fields[1:] {
			n, _ := strconv.ParseUint(v, 10, 64)
			if i >= 8 { // guest time is already counted in user
				break
			}
			total += n
			if i == 3 || i == 4 { // idle + iowait
				idle += n
			}
		}
	}
	return
}

func memInfo() map[string]uint64 {
	out := map[string]uint64{}
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fs := strings.Fields(v)
		if len(fs) > 0 {
			n, _ := strconv.ParseUint(fs[0], 10, 64)
			out[k] = n * 1024
		}
	}
	return out
}

// physNet sums traffic over interfaces backed by a device (skips lo, bridges, taps, veths).
func physNet() (rx, tx uint64) {
	ents, _ := os.ReadDir("/sys/class/net")
	for _, e := range ents {
		if _, err := os.Stat("/sys/class/net/" + e.Name() + "/device"); err != nil {
			continue
		}
		rx += sysNetStat(e.Name(), "rx_bytes")
		tx += sysNetStat(e.Name(), "tx_bytes")
	}
	return
}

func sysNetStat(iface, name string) uint64 {
	if iface == "" {
		return 0
	}
	raw, err := os.ReadFile("/sys/class/net/" + iface + "/statistics/" + name)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	return n
}

// procStat returns utime+stime ticks and resident memory of a process.
func procStat(pid int) (ticks, rss uint64) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return
	}
	s := string(raw)
	if i := strings.LastIndexByte(s, ')'); i >= 0 {
		f := strings.Fields(s[i+1:])
		if len(f) > 22 {
			u, _ := strconv.ParseUint(f[11], 10, 64)
			st, _ := strconv.ParseUint(f[12], 10, 64)
			pages, _ := strconv.ParseUint(f[21], 10, 64)
			ticks = u + st
			rss = pages * uint64(os.Getpagesize())
		}
	}
	return
}

func Info() HostInfo {
	hi := HostInfo{CPUs: runtime.NumCPU()}
	hi.Hostname, _ = os.Hostname()
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		hi.Kernel = strings.TrimSpace(string(raw))
	}
	if f, err := os.Open("/proc/cpuinfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), ":"); ok && strings.TrimSpace(k) == "model name" {
				hi.CPUModel = strings.TrimSpace(v)
				break
			}
		}
		f.Close()
	}
	_, err := os.Stat("/dev/kvm")
	hi.KVM = err == nil
	if raw, err := os.ReadFile("/proc/uptime"); err == nil {
		f := strings.Fields(string(raw))
		if len(f) > 0 {
			up, _ := strconv.ParseFloat(f[0], 64)
			hi.Uptime = int64(up)
		}
	}
	return hi
}
