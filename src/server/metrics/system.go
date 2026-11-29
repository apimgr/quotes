package metrics

import (
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
)

type systemCollector struct {
	dataDir string
	metrics metricSet
}

func newSystemCollector(dataDir string, metrics metricSet) *systemCollector {
	return &systemCollector{dataDir: dataDir, metrics: metrics}
}

func (c *systemCollector) collect() {
	if values, err := cpu.Percent(0, false); err == nil && len(values) > 0 {
		c.metrics.systemCPU.Set(values[0])
	}
	if memory, err := mem.VirtualMemory(); err == nil {
		c.metrics.systemMemPercent.Set(memory.UsedPercent)
		c.metrics.systemMemUsed.Set(float64(memory.Used))
		c.metrics.systemMemAll.Set(float64(memory.Total))
	}
	if c.dataDir != "" {
		if usage, err := disk.Usage(c.dataDir); err == nil {
			c.metrics.systemDiskPercent.WithLabelValues(c.dataDir).Set(usage.UsedPercent)
			c.metrics.systemDiskUsed.WithLabelValues(c.dataDir).Set(float64(usage.Used))
			c.metrics.systemDiskAll.WithLabelValues(c.dataDir).Set(float64(usage.Total))
		}
	}
}
