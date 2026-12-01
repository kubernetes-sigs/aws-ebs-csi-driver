//go:build linux

// Copyright 2024 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the 'License');
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//    http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an 'AS IS' BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package metrics

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

const (
	// Counter metrics.
	metricReadOps         = namespace + "read_ops_total"
	metricWriteOps        = namespace + "write_ops_total"
	metricReadBytes       = namespace + "read_bytes_total"
	metricWriteBytes      = namespace + "write_bytes_total"
	metricReadOpsSeconds  = namespace + "read_seconds_total"
	metricWriteOpsSeconds = namespace + "write_seconds_total"
	metricExceededIOPS    = namespace + "exceeded_iops_seconds_total"
	metricExceededTP      = namespace + "exceeded_tp_seconds_total"
	metricEC2ExceededIOPS = namespace + "ec2_exceeded_iops_seconds_total"
	metricEC2ExceededTP   = namespace + "ec2_exceeded_tp_seconds_total"
	metricTrimOps         = namespace + "trim_ops_total"
	nvmeCollectorScrapes  = namespace + "nvme_collector_scrapes_total"
	nvmeCollectorErrors   = namespace + "nvme_collector_errors_total"

	// Gauge metrics.
	metricVolumeQueueLength = namespace + "volume_queue_length"
	metricVolumeHealth      = namespace + "volume_health"

	metricVolumeFailoverReadiness    = namespace + "volume_failover_readiness"
	metricVolumeReplicationDataState = namespace + "volume_replication_data_state"

	// Histogram metrics.
	metricReadLatency     = namespace + "read_io_latency_seconds"
	metricWriteLatency    = namespace + "write_io_latency_seconds"
	nvmeCollectorDuration = namespace + "nvme_collector_duration_seconds"

	// Conversion factor.
	microsecondsInSeconds = 1e6

	ebsStatsLogPageID  = 0xD0
	ebsHealthLogPageID = 0xD1

	ebsMagic = 0x3C23B510

	nvmeIoctlAdminCmd    = 0xC0484E41
	nvmeGetLogPageOpcode = 0x02

	nvmeStatusCodeMask      = 0xFF
	nvmeStatusCodeTypeMask  = 0x7
	nvmeStatusCodeTypeShift = 8

	nvmeSCTCommandSpecific = 0x1
	nvmeSCInvalidLogPage   = 0x09

	ebsStatsLogPageNUMD = 1024

	volumeHealthMask     = 0x1
	ebsHealthLogPageSize = 12
	ebsHealthLogPageNUMD = ebsHealthLogPageSize/4 - 1
)

// EBSMetrics represents the parsed metrics from the NVMe 0xD0 stats log page.
// Blank (_) fields are reserved bytes in the log page.
type EBSMetrics struct {
	EBSMagic              uint64
	ReadOps               uint64
	WriteOps              uint64
	ReadBytes             uint64
	WriteBytes            uint64
	TotalReadTime         uint64
	TotalWriteTime        uint64
	EBSIOPSExceeded       uint64
	EBSThroughputExceeded uint64
	EC2IOPSExceeded       uint64
	EC2ThroughputExceeded uint64
	QueueLength           uint64
	VolumeHealth          uint8
	_                     [31]byte
	TrimOps               uint64
	_                     [376]byte
	ReadLatency           Histogram
	WriteLatency          Histogram
}

type mazHealthLogPage struct {
	Magic   uint32
	Version uint32
	Status  uint8
}

type mazHealth struct {
	FailoverReadiness    uint8
	ReplicationDataState uint8
}

type Histogram struct {
	BinCount uint64
	Bins     [64]HistogramBin
}

type HistogramBin struct {
	Lower uint64
	Upper uint64
	Count uint64
}

// As defined in <linux/nvme_ioctl.h>.
type nvmePassthruCommand struct {
	opcode      uint8
	flags       uint8
	rsvd1       uint16
	nsid        uint32
	cdw2        uint32
	cdw3        uint32
	metadata    uint64
	addr        uint64
	metadataLen uint32
	dataLen     uint32
	cdw10       uint32
	cdw11       uint32
	cdw12       uint32
	cdw13       uint32
	cdw14       uint32
	cdw15       uint32
	timeoutMs   uint32
	result      uint32
}

type NVMECollector struct {
	metrics            map[string]*prometheus.Desc
	csiMountPointPath  string
	instanceID         string
	collectionDuration prometheus.Histogram
	scrapesTotal       prometheus.Counter
	scrapeErrorsTotal  prometheus.Counter
}

var (
	ErrInvalidEBSMagic              = errors.New("invalid EBS magic number")
	errUnsupportedEBSLogPageVersion = errors.New("unsupported EBS log page version")
	ErrParseLogPage                 = errors.New("failed to parse log page")
)

// NewNVMECollector creates a new instance of NVMECollector.
func NewNVMECollector(path, instanceID string) *NVMECollector {
	variableLabels := []string{"volume_id"}
	constLabels := prometheus.Labels{"instance_id": instanceID}

	return &NVMECollector{
		metrics: map[string]*prometheus.Desc{
			metricReadOps:           prometheus.NewDesc(metricReadOps, "The total number of completed read operations.", variableLabels, constLabels),
			metricWriteOps:          prometheus.NewDesc(metricWriteOps, "The total number of completed write operations.", variableLabels, constLabels),
			metricReadBytes:         prometheus.NewDesc(metricReadBytes, "The total number of read bytes transferred.", variableLabels, constLabels),
			metricWriteBytes:        prometheus.NewDesc(metricWriteBytes, "The total number of write bytes transferred.", variableLabels, constLabels),
			metricReadOpsSeconds:    prometheus.NewDesc(metricReadOpsSeconds, "The total time spent, in seconds, by all completed read operations.", variableLabels, constLabels),
			metricWriteOpsSeconds:   prometheus.NewDesc(metricWriteOpsSeconds, "The total time spent, in seconds, by all completed write operations.", variableLabels, constLabels),
			metricExceededIOPS:      prometheus.NewDesc(metricExceededIOPS, "The total time, in seconds, that IOPS demand exceeded the volume's provisioned IOPS performance.", variableLabels, constLabels),
			metricExceededTP:        prometheus.NewDesc(metricExceededTP, "The total time, in seconds, that throughput demand exceeded the volume's provisioned throughput performance.", variableLabels, constLabels),
			metricEC2ExceededIOPS:   prometheus.NewDesc(metricEC2ExceededIOPS, "The total time, in seconds, that the EBS volume exceeded the attached Amazon EC2 instance's maximum IOPS performance.", variableLabels, constLabels),
			metricEC2ExceededTP:     prometheus.NewDesc(metricEC2ExceededTP, "The total time, in seconds, that the EBS volume exceeded the attached Amazon EC2 instance's maximum throughput performance.", variableLabels, constLabels),
			metricTrimOps:           prometheus.NewDesc(metricTrimOps, "The total number of completed TRIM operations.", variableLabels, constLabels),
			metricVolumeQueueLength: prometheus.NewDesc(metricVolumeQueueLength, "The number of read and write operations waiting to be completed.", variableLabels, constLabels),
			metricVolumeHealth:      prometheus.NewDesc(metricVolumeHealth, "The EBS volume health value: 0 is healthy and 1 is unhealthy. Reported only for Multi-AZ volumes.", variableLabels, constLabels),
			metricReadLatency:       prometheus.NewDesc(metricReadLatency, "The number of read operations completed within each latency bin, in seconds.", variableLabels, constLabels),
			metricWriteLatency:      prometheus.NewDesc(metricWriteLatency, "The number of write operations completed within each latency bin, in seconds.", variableLabels, constLabels),

			metricVolumeFailoverReadiness:    prometheus.NewDesc(metricVolumeFailoverReadiness, "The EBS VolumeFailoverReadiness value: 0 is ready and 1 is not ready. Reported only for Multi-AZ volumes.", variableLabels, constLabels),
			metricVolumeReplicationDataState: prometheus.NewDesc(metricVolumeReplicationDataState, "The EBS VolumeReplicationDataState value: 0 is in sync, 1 is catching up, and 2 is out of sync. Reported only for Multi-AZ volumes.", variableLabels, constLabels),
		},
		// Clean CSI mount point path to normalize path
		// Add trailing slash back that Clean prunes
		csiMountPointPath: filepath.Clean(path) + "/",
		instanceID:        instanceID,
		collectionDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:        nvmeCollectorDuration,
			Help:        "Histogram of NVMe collector scrape duration in seconds.",
			Buckets:     []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
			ConstLabels: constLabels,
		}),
		scrapesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        nvmeCollectorScrapes,
			Help:        "Total number of NVMe collector scrapes.",
			ConstLabels: constLabels,
		}),
		scrapeErrorsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name:        nvmeCollectorErrors,
			Help:        "Total number of NVMe collector scrape errors.",
			ConstLabels: constLabels,
		}),
	}
}

func registerNVMECollector(r *MetricRecorder, csiMountPointPath, instanceID string) {
	collector := NewNVMECollector(csiMountPointPath, instanceID)
	r.registry.MustRegister(collector)
}

// Describe sends the descriptor of each metric in the NVMECollector to Prometheus.
func (c *NVMECollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range c.metrics {
		ch <- desc
	}
	ch <- c.collectionDuration.Desc()
	ch <- c.scrapesTotal.Desc()
	ch <- c.scrapeErrorsTotal.Desc()
}

// Collect is invoked by Prometheus at collection time.
func (c *NVMECollector) Collect(ch chan<- prometheus.Metric) {
	c.scrapesTotal.Inc()
	start := time.Now()
	defer func() {
		duration := time.Since(start).Seconds()
		c.collectionDuration.Observe(duration)

		ch <- c.collectionDuration
		ch <- c.scrapesTotal
		ch <- c.scrapeErrorsTotal
	}()

	devicePaths, err := getCSIManagedDevices(c.csiMountPointPath)
	if err != nil {
		klog.Errorf("Error getting NVMe devices: %v", err)
		c.scrapeErrorsTotal.Inc()
		return
	} else if len(devicePaths) == 0 {
		klog.V(8).InfoS("No NVMe devices found")
		return
	}

	devices, err := fetchDevicePathToVolumeIDMapping(devicePaths)
	if err != nil {
		klog.Errorf("Error getting volume IDs: %v", err)
		c.scrapeErrorsTotal.Inc()
		return
	}

	for devicePath, volumeID := range devices {
		data, err := getNVMEMetrics(devicePath)
		if err != nil {
			klog.Errorf("Error collecting metrics for device %s: %v", devicePath, err)
			c.scrapeErrorsTotal.Inc()
			continue
		}

		metrics, err := parseLogPage(data)
		if err != nil {
			klog.Errorf("Error parsing metrics for device %s: %v", devicePath, err)
			c.scrapeErrorsTotal.Inc()
			continue
		}

		// Send all collected metrics to Prometheus
		ch <- prometheus.MustNewConstMetric(c.metrics[metricReadOps], prometheus.CounterValue, float64(metrics.ReadOps), volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricWriteOps], prometheus.CounterValue, float64(metrics.WriteOps), volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricReadBytes], prometheus.CounterValue, float64(metrics.ReadBytes), volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricWriteBytes], prometheus.CounterValue, float64(metrics.WriteBytes), volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricReadOpsSeconds], prometheus.CounterValue, float64(metrics.TotalReadTime)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricWriteOpsSeconds], prometheus.CounterValue, float64(metrics.TotalWriteTime)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricExceededIOPS], prometheus.CounterValue, float64(metrics.EBSIOPSExceeded)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricExceededTP], prometheus.CounterValue, float64(metrics.EBSThroughputExceeded)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricEC2ExceededIOPS], prometheus.CounterValue, float64(metrics.EC2IOPSExceeded)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricEC2ExceededTP], prometheus.CounterValue, float64(metrics.EC2ThroughputExceeded)/microsecondsInSeconds, volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricTrimOps], prometheus.CounterValue, float64(metrics.TrimOps), volumeID)
		ch <- prometheus.MustNewConstMetric(c.metrics[metricVolumeQueueLength], prometheus.GaugeValue, float64(metrics.QueueLength), volumeID)

		health, ok, err := collectMAZHealth(devicePath)
		switch {
		case err != nil:
			klog.Errorf("Error collecting Multi-AZ health for device %s: %v", devicePath, err)
			c.scrapeErrorsTotal.Inc()
		case ok:
			ch <- prometheus.MustNewConstMetric(c.metrics[metricVolumeHealth], prometheus.GaugeValue, float64(metrics.VolumeHealth), volumeID)
			ch <- prometheus.MustNewConstMetric(c.metrics[metricVolumeFailoverReadiness], prometheus.GaugeValue, float64(health.FailoverReadiness), volumeID)
			ch <- prometheus.MustNewConstMetric(c.metrics[metricVolumeReplicationDataState], prometheus.GaugeValue, float64(health.ReplicationDataState), volumeID)
		}

		// Read Latency Histogram
		readCount, readBuckets := convertHistogram(metrics.ReadLatency)
		ch <- prometheus.MustNewConstHistogram(
			c.metrics[metricReadLatency],
			readCount,
			0,
			readBuckets,
			volumeID,
		)

		// Write Latency Histogram
		writeCount, writeBuckets := convertHistogram(metrics.WriteLatency)
		ch <- prometheus.MustNewConstHistogram(
			c.metrics[metricWriteLatency],
			writeCount,
			0,
			writeBuckets,
			volumeID,
		)
	}
}

// convertHistogram converts the Histogram structure to a format suitable for Prometheus histogram metrics.
func convertHistogram(hist Histogram) (uint64, map[float64]uint64) {
	var count uint64
	buckets := make(map[float64]uint64)

	for i := uint64(0); i < hist.BinCount && i < 64; i++ {
		count += hist.Bins[i].Count
		buckets[float64(hist.Bins[i].Upper)/microsecondsInSeconds] = count
	}

	return count, buckets
}

// getNVMEMetrics reads the EBS 0xD0 stats log page from the NVMe device at the given path.
func getNVMEMetrics(devicePath string) ([]byte, error) {
	bufferLen := binary.Size(EBSMetrics{})
	data, status, err := readLogPage(devicePath, ebsStatsLogPageID, ebsStatsLogPageNUMD, bufferLen)
	if err != nil {
		return nil, fmt.Errorf("getNVMEMetrics: %w", err)
	}
	if status != 0 {
		return nil, fmt.Errorf("getNVMEMetrics: ioctl command failed with status %d", status)
	}
	return data, nil
}

func readLogPage(devicePath string, logPageID, numd uint32, bufferLen int) ([]byte, uintptr, error) {
	if bufferLen > math.MaxUint32 || bufferLen <= 0 {
		return nil, 0, fmt.Errorf("invalid buffer size: %d", bufferLen)
	}

	// Allocate before opening the device to keep it open for less time.
	data := make([]byte, bufferLen)
	cmd := nvmePassthruCommand{
		opcode:  nvmeGetLogPageOpcode,
		addr:    uint64(uintptr(unsafe.Pointer(&data[0]))),
		nsid:    1,
		dataLen: uint32(bufferLen),
		cdw10:   logPageID | (numd << 16),
	}

	// NVMe ioctl does not require a write handle.
	f, err := os.OpenFile(devicePath, os.O_RDONLY, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("error opening device: %w", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			klog.ErrorS(err, "Failed to close device file", "devicePath", devicePath)
		}
	}()

	status, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), nvmeIoctlAdminCmd, uintptr(unsafe.Pointer(&cmd)))
	if errno != 0 {
		return nil, 0, fmt.Errorf("ioctl error %w", errno)
	}

	return data, status, nil
}

// parseLogPage parses the binary data from an EBS 0xD0 log page into EBSMetrics.
func parseLogPage(data []byte) (EBSMetrics, error) {
	var metrics EBSMetrics
	reader := bytes.NewReader(data)

	if err := binary.Read(reader, binary.LittleEndian, &metrics); err != nil {
		return EBSMetrics{}, fmt.Errorf("%w: %w", ErrParseLogPage, err)
	}

	if metrics.EBSMagic != ebsMagic {
		return EBSMetrics{}, fmt.Errorf("%w: %x", ErrInvalidEBSMagic, metrics.EBSMagic)
	}

	metrics.VolumeHealth &= volumeHealthMask
	return metrics, nil
}

func collectMAZHealth(devicePath string) (mazHealth, bool, error) {
	data, status, err := readLogPage(devicePath, ebsHealthLogPageID, ebsHealthLogPageNUMD, ebsHealthLogPageSize)
	if err != nil {
		return mazHealth{}, false, fmt.Errorf("reading Multi-AZ health log page: %w", err)
	}
	if status != 0 {
		if isInvalidLogPage(status) {
			return mazHealth{}, false, nil
		}
		return mazHealth{}, false, fmt.Errorf("multi-AZ health log page returned NVMe status 0x%x", status)
	}

	health, err := parseMAZHealthLogPage(data)
	if err != nil {
		return mazHealth{}, false, fmt.Errorf("parsing Multi-AZ health log page: %w", err)
	}
	return health, true, nil
}

func isInvalidLogPage(status uintptr) bool {
	sc := status & nvmeStatusCodeMask
	sct := (status >> nvmeStatusCodeTypeShift) & nvmeStatusCodeTypeMask
	return sct == nvmeSCTCommandSpecific && sc == nvmeSCInvalidLogPage
}

func parseMAZHealthLogPage(data []byte) (mazHealth, error) {
	var page mazHealthLogPage
	reader := bytes.NewReader(data)

	if err := binary.Read(reader, binary.LittleEndian, &page); err != nil {
		return mazHealth{}, fmt.Errorf("%w: %w", ErrParseLogPage, err)
	}

	if page.Magic != ebsMagic {
		return mazHealth{}, fmt.Errorf("%w: %x", ErrInvalidEBSMagic, page.Magic)
	}
	if page.Version != 0 {
		return mazHealth{}, fmt.Errorf("%w: %d", errUnsupportedEBSLogPageVersion, page.Version)
	}
	return mazHealth{
		FailoverReadiness:    page.Status & 0x1,
		ReplicationDataState: (page.Status >> 1) & 0x3,
	}, nil
}

// getCSIManagedDevices returns a slice of unique device paths for NVMe devices mounted under the given path.
func getCSIManagedDevices(path string) ([]string, error) {
	if len(path) == 0 {
		klog.V(4).InfoS("getCSIManagedDevices: empty path provided, no devices will be matched")
		return []string{}, nil
	}

	deviceMap := make(map[string]bool)

	// Read /proc/self/mountinfo to identify NVMe devices
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, fmt.Errorf("getCSIManagedDevices: error reading mountinfo: %w", err)
	}

	lines := strings.SplitSeq(string(mountinfo), "\n")
	for line := range lines {
		fields := strings.Fields(line)

		// https://man7.org/linux/man-pages/man5/proc.5.html
		if len(fields) < 10 {
			continue // Skip lines with insufficient fields
		}

		mountPoint := fields[4]
		if !strings.HasPrefix(mountPoint, path) {
			continue
		}

		// Check mount source (field 3) for directly mounted NVMe devices
		m := fields[3]
		if strings.HasPrefix(m, "/nvme") {
			device := "/dev" + m
			deviceMap[device] = true
		}

		// Check root (field 9) for block devices
		r := fields[9]
		if strings.HasPrefix(r, "/dev/nvme") {
			deviceMap[r] = true
		}
	}

	devices := make([]string, 0, len(deviceMap))
	for device := range deviceMap {
		devices = append(devices, device)
	}

	return devices, nil
}

type BlockDevice struct {
	Name   string `json:"name"`
	Serial string `json:"serial"`
}

type LsblkOutput struct {
	BlockDevices []BlockDevice `json:"blockdevices"`
}

// mapDevicePathsToVolumeIDs takes a list of device paths and lsblk output, and returns a map of device paths to volume IDs.
func mapDevicePathsToVolumeIDs(devicePaths []string, lsblkOutput []byte) (map[string]string, error) {
	m := make(map[string]string)

	var lsblkData LsblkOutput
	if err := json.Unmarshal(lsblkOutput, &lsblkData); err != nil {
		return nil, fmt.Errorf("mapDevicePathsToVolumeIDs: error unmarshaling JSON: %w", err)
	}

	for _, device := range lsblkData.BlockDevices {
		devicePath := "/dev/" + device.Name

		for _, path := range devicePaths {
			if strings.HasPrefix(path, devicePath) {
				volumeID := device.Serial

				if strings.HasPrefix(volumeID, "vol") && !strings.HasPrefix(volumeID, "vol-") {
					volumeID = "vol-" + volumeID[3:]
				}

				m[path] = volumeID
				break
			}
		}
	}

	return m, nil
}

func executeLsblk() ([]byte, error) {
	// TODO: Pass context down from Prometheus handler
	cmd := exec.CommandContext(context.TODO(), "lsblk", "-nd", "--json", "-o", "NAME,SERIAL")
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("executeLsblk: error running lsblk: %w", err)
	}
	return output, nil
}

func fetchDevicePathToVolumeIDMapping(devicePaths []string) (map[string]string, error) {
	output, err := executeLsblk()
	if err != nil {
		return nil, fmt.Errorf("fetchDevicePathToVolumeIDMapping: %w", err)
	}

	return mapDevicePathsToVolumeIDs(devicePaths, output)
}
