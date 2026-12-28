// Package containermetrics collects per-container resource and health metrics
// using the Docker API. Coolify-managed containers are identified via labels
// (coolify.managed=true) and reported with project/app metadata as attributes.
// Non-Coolify containers on the host are also collected as a fallback.
package containermetrics

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	dockerclient "github.com/moby/moby/client"

	domainmetrics "hostlink/domain/metrics"
	"hostlink/internal/dockerutil"
)

type Collector interface {
	Collect(ctx context.Context) ([]ContainerMetricSet, error)
}

type ContainerMetricSet struct {
	Attributes domainmetrics.ContainerAttributes
	Metrics    domainmetrics.ContainerMetrics
}

// lastStats tracks cumulative network/block I/O counters between collections
// so we can compute per-second rates via delta.
type lastStats struct {
	rxBytes     uint64
	txBytes     uint64
	readBytes   uint64
	writeBytes  uint64
	collectedAt time.Time
}

// dockerStatsJSON is a minimal decode of the Docker stats API response.
// Defined inline to avoid importing docker/api/types which has many transitive deps.
type dockerStatsJSON struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     int    `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
	BlkioStats struct {
		IoServiceBytesRecursive []struct {
			Op    string `json:"op"`
			Value uint64 `json:"value"`
		} `json:"io_service_bytes_recursive"`
	} `json:"blkio_stats"`
	PidsStats struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
}

type containerCollector struct {
	client    *dockerclient.Client
	mu        sync.Mutex
	lastStats map[string]lastStats // keyed by container ID
}

func New() Collector {
	cli, err := dockerclient.New(dockerclient.FromEnv)
	if err != nil {
		// Docker unavailable — return a collector that reports nothing
		return &containerCollector{lastStats: make(map[string]lastStats)}
	}
	return &containerCollector{
		client:    cli,
		lastStats: make(map[string]lastStats),
	}
}

func (cc *containerCollector) Collect(ctx context.Context) ([]ContainerMetricSet, error) {
	if cc.client == nil {
		return nil, nil
	}

	containers, err := cc.listCoolifyContainers(ctx)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}

	var results []ContainerMetricSet
	listed := make(map[string]bool, len(containers))
	for _, c := range containers {
		listed[c.ID] = true
		ms, err := cc.collectOne(ctx, c.ID, c.Names, c.Image, c.Labels)
		if err != nil {
			// Non-fatal: one bad container shouldn't stop the rest
			continue
		}
		results = append(results, ms)
	}
	cc.forgetExcept(listed)
	return results, nil
}

// forgetExcept drops the I/O baselines of containers no longer listed, so a
// redeploy's old containers do not stay in memory for the agent's lifetime.
func (cc *containerCollector) forgetExcept(listed map[string]bool) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	for id := range cc.lastStats {
		if !listed[id] {
			delete(cc.lastStats, id)
		}
	}
}

// workingSetBytes is the memory a container uses without the page cache the kernel
// can reclaim, as docker stats reports it: usage minus total_inactive_file on
// cgroup v1 (which also has inactive_file, without child cgroups), inactive_file on
// cgroup v2, cache on old v1 hosts with neither. Counting
// page cache made a container that had read a large file look out of memory (a
// local repro read 1.73 GB where docker stats read 148 MiB).
func workingSetBytes(usage uint64, stats map[string]uint64) uint64 {
	for _, key := range []string{"total_inactive_file", "inactive_file", "cache"} {
		if reclaimable, ok := stats[key]; ok {
			if reclaimable > usage {
				return usage
			}
			return usage - reclaimable
		}
	}
	return usage
}

// perSecond is a cumulative counter's rate between two samples. A counter lower
// than its previous value was reset (docker restart keeps the container id but its
// counters start again): that sample reads 0, where the unsigned subtraction used
// to wrap to about 1e18 bytes a second.
func perSecond(current, previous uint64, elapsedSeconds float64) float64 {
	if elapsedSeconds <= 0 || current < previous {
		return 0
	}
	return float64(current-previous) / elapsedSeconds
}

// listCoolifyContainers returns Coolify-managed running containers.
// Falls back to all running containers if no Coolify containers are found.
func (cc *containerCollector) listCoolifyContainers(ctx context.Context) ([]container.Summary, error) {
	f := make(dockerclient.Filters).Add("label", "coolify.managed=true").Add("status", "running")

	coolify, err := cc.client.ContainerList(ctx, dockerclient.ContainerListOptions{Filters: f})
	if err != nil {
		return nil, err
	}
	if len(coolify.Items) > 0 {
		return coolify.Items, nil
	}

	// Fallback: all running containers (host without Coolify)
	all, err := cc.client.ContainerList(ctx, dockerclient.ContainerListOptions{
		Filters: make(dockerclient.Filters).Add("status", "running"),
	})
	return all.Items, err
}

func (cc *containerCollector) collectOne(
	ctx context.Context,
	id string,
	names []string,
	image string,
	labels map[string]string,
) (ContainerMetricSet, error) {
	// Stats (CPU, memory, network, block I/O)
	// IncludePreviousSample: the CPU percentage below is the delta against
	// precpu_stats, which a single (one-shot) sample leaves empty.
	statsReader, err := cc.client.ContainerStats(ctx, id, dockerclient.ContainerStatsOptions{IncludePreviousSample: true})
	if err != nil {
		return ContainerMetricSet{}, fmt.Errorf("stats %s: %w", id[:12], err)
	}
	defer statsReader.Body.Close()

	var raw dockerStatsJSON
	if err := json.NewDecoder(statsReader.Body).Decode(&raw); err != nil {
		return ContainerMetricSet{}, fmt.Errorf("decode stats %s: %w", id[:12], err)
	}

	// Inspect (restart count, exit code, status, uptime)
	inspected, err := cc.client.ContainerInspect(ctx, id, dockerclient.ContainerInspectOptions{})
	if err != nil {
		return ContainerMetricSet{}, fmt.Errorf("inspect %s: %w", id[:12], err)
	}
	inspect := inspected.Container

	m := domainmetrics.ContainerMetrics{
		Up:           inspect.State.Running,
		PIDs:         int(raw.PidsStats.Current),
		RestartCount: inspect.RestartCount,
		ExitCode:     inspect.State.ExitCode,
		Status:       string(inspect.State.Status),
	}

	// CPU %
	cpuDelta := float64(raw.CPUStats.CPUUsage.TotalUsage - raw.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(raw.CPUStats.SystemCPUUsage - raw.PreCPUStats.SystemCPUUsage)
	numCPUs := raw.CPUStats.OnlineCPUs
	if numCPUs == 0 {
		numCPUs = len(raw.CPUStats.CPUUsage.PercpuUsage)
	}
	if sysDelta > 0 && cpuDelta > 0 && numCPUs > 0 {
		m.CPUPercent = (cpuDelta / sysDelta) * float64(numCPUs) * 100.0
	}

	memUsed := workingSetBytes(raw.MemoryStats.Usage, raw.MemoryStats.Stats)
	m.MemoryUsageBytes = int64(memUsed)
	m.MemoryLimitBytes = int64(raw.MemoryStats.Limit)
	if raw.MemoryStats.Limit > 0 {
		m.MemoryPercent = float64(memUsed) / float64(raw.MemoryStats.Limit) * 100.0
	}

	// Network I/O (cumulative → delta → per-sec)
	var rxTotal, txTotal uint64
	for _, net := range raw.Networks {
		rxTotal += net.RxBytes
		txTotal += net.TxBytes
	}

	// Block I/O (cumulative → delta → per-sec)
	var blkRead, blkWrite uint64
	for _, entry := range raw.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(entry.Op) {
		case "read":
			blkRead += entry.Value
		case "write":
			blkWrite += entry.Value
		}
	}

	cc.mu.Lock()
	prev, hasPrev := cc.lastStats[id]
	now := time.Now()
	cc.lastStats[id] = lastStats{
		rxBytes:     rxTotal,
		txBytes:     txTotal,
		readBytes:   blkRead,
		writeBytes:  blkWrite,
		collectedAt: now,
	}
	cc.mu.Unlock()

	if hasPrev {
		elapsed := now.Sub(prev.collectedAt).Seconds()
		m.NetRxBytesPerSec = perSecond(rxTotal, prev.rxBytes, elapsed)
		m.NetTxBytesPerSec = perSecond(txTotal, prev.txBytes, elapsed)
		m.BlockReadBytesPerSec = perSecond(blkRead, prev.readBytes, elapsed)
		m.BlockWriteBytesPerSec = perSecond(blkWrite, prev.writeBytes, elapsed)
	}

	// Uptime
	if inspect.State.Running && inspect.State.StartedAt != "" {
		if startedAt, err := time.Parse(time.RFC3339Nano, inspect.State.StartedAt); err == nil {
			m.UptimeSeconds = int64(time.Since(startedAt).Seconds())
		}
	}

	// Resolve a human-readable name for the container. We prioritize Coolify's
	// internal name label, followed by Docker Compose service names, before
	// falling back to the raw Docker container name or truncated ID.
	name := dockerutil.ResolveContainerName(id, names, labels)

	attrs := domainmetrics.ContainerAttributes{
		ContainerID:          id[:12],
		ContainerName:        name,
		Image:                image,
		CoolifyAppID:         labels["coolify.applicationId"],
		CoolifyProjectID:     labels["coolify.projectId"],
		CoolifyEnvironmentID: labels["coolify.environmentId"],
		CoolifyType:          labels["coolify.type"],
		CoolifyName:          labels["coolify.name"],
		CoolifyServiceID:     coolifyServiceID(labels),
	}

	return ContainerMetricSet{Attributes: attrs, Metrics: m}, nil
}

// coolifyServiceID returns the Coolify SERVICE resource uuid for a container so
// the control plane can tie its metrics to the CoolifyService. Coolify tags a
// service's containers with coolify.serviceId; for its docker-compose-based
// services (Twenty, n8n) that same uuid is also the compose project name. The
// control plane's per-project resource map is keyed by this uuid, whereas
// container_name/coolify_name are per-component human names ("twenty", "worker")
// that don't contain it. Empty for standalone apps/databases, which the control
// plane attributes by other means (coolify_app_id / container name).
func coolifyServiceID(labels map[string]string) string {
	if v := labels["coolify.serviceId"]; v != "" {
		return v
	}
	return labels["com.docker.compose.project"]
}
