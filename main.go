package main

import (
	"context"
	"crypto/aes"
	crand "crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"math"
	"math/rand"
	"net"
	"os"
	"os/signal"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsclientset "k8s.io/metrics/pkg/client/clientset/versioned"
)

type Config struct {
	TargetCPUUtilization      float64
	TargetMemoryUtilization   float64
	MinCPUUtilization         float64
	MinMemoryUtilization      float64
	MinNetworkUtilizationMbps float64
	MonitorInterval           time.Duration
	ScaleUpDelay              time.Duration
	ScaleDownDelay            time.Duration
	NetworkWorkerInterval     time.Duration
	MaxMemoryMB               int64
	NetworkBurstBytes         int
	NodeName                  string
	EnableMemoryUtilization   bool
	NetworkInterface          string
}

type ResourceBurner struct {
	config        Config
	k8sClient     kubernetes.Interface
	metricsClient metricsclientset.Interface

	// Resource control
	memoryData       []byte
	memoryMutex      sync.RWMutex
	cpuWorkers       int
	cpuMutex         sync.RWMutex
	stopChannels     []chan bool
	networkWorkers   int
	networkMutex     sync.RWMutex
	networkStopChans []chan bool

	// State tracking
	cpuScale        scaleState
	memoryScale     scaleState
	networkScale    scaleState
	lastNetworkAt   time.Time
	lastNetworkTxRx int64
	networkRateMu   sync.Mutex
	networkErrorMu  sync.Mutex
	lastNetworkErr  string
	lastNetworkLog  time.Time

	// CPU percentile tracking
	cpuSamples     []float64
	cpuSampleMutex sync.RWMutex
}

var l = []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")

const (
	procNetDevPath                 = "/proc/net/dev"
	defaultNetworkBurstPayloadSize = 1400
	defaultNetworkBurstBytes       = 64 * 1024
	maxUDPIPv4PayloadSize          = 65507
	udpIPv4HeaderSize              = 28
	networkErrorLogInterval        = 30 * time.Second
)

func rnd(n int) string {
	s := make([]rune, n)
	for i := range s {
		s[i] = l[rand.Intn(len(l))]
	}
	return string(s)
}

func encrypt(k string, m string) string {
	c, _ := aes.NewCipher([]byte(k))
	msg := make([]byte, len(m))
	c.Encrypt(msg, []byte(m))
	return hex.EncodeToString(msg)
}

func decrypt(k string, m string) string {
	txt, _ := hex.DecodeString(m)
	c, _ := aes.NewCipher([]byte(k))
	msg := make([]byte, len(txt))
	c.Decrypt(msg, txt)
	return string(msg)
}

func NewResourceBurner() (*ResourceBurner, error) {
	config, err := loadConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to load config: %v", err)
	}

	// Create in-cluster config.
	k8sConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create k8s config: %v", err)
	}

	k8sClient, err := kubernetes.NewForConfig(k8sConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create k8s client: %v", err)
	}

	metricsClient, err := metricsclientset.NewForConfig(k8sConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create metrics client: %v", err)
	}

	return &ResourceBurner{
		config:           config,
		k8sClient:        k8sClient,
		metricsClient:    metricsClient,
		memoryData:       make([]byte, 0),
		cpuWorkers:       0,
		stopChannels:     make([]chan bool, 0),
		networkWorkers:   0,
		networkStopChans: make([]chan bool, 0),
		cpuSamples:       make([]float64, 0),
	}, nil
}

func loadConfig() (Config, error) {
	config := Config{
		TargetCPUUtilization:      getEnvFloat("TARGET_CPU_UTILIZATION", 80.0),
		TargetMemoryUtilization:   getEnvFloat("TARGET_MEMORY_UTILIZATION", 80.0),
		MinCPUUtilization:         getEnvFloat("MIN_CPU_UTILIZATION", 20.0),
		MinMemoryUtilization:      getEnvFloat("MIN_MEMORY_UTILIZATION", 20.0),
		MinNetworkUtilizationMbps: getEnvFloat("MIN_NETWORK_UTILIZATION_MBPS", 20.0),
		MonitorInterval:           time.Duration(getEnvInt("MONITOR_INTERVAL_SECONDS", 30)) * time.Second,
		ScaleUpDelay:              time.Duration(getEnvInt("SCALE_UP_DELAY_SECONDS", 60)) * time.Second,
		ScaleDownDelay:            time.Duration(getEnvInt("SCALE_DOWN_DELAY_SECONDS", 120)) * time.Second,
		NetworkWorkerInterval:     time.Duration(getEnvInt("NETWORK_WORKER_INTERVAL_MS", 100)) * time.Millisecond,
		MaxMemoryMB:               int64(getEnvInt("MAX_MEMORY_MB", 1024)),
		NetworkBurstBytes:         getEnvInt("NETWORK_BURST_BYTES", defaultNetworkBurstBytes),
		NodeName:                  os.Getenv("NODE_NAME"),
		EnableMemoryUtilization:   getEnvBool("ENABLE_MEMORY_UTILIZATION", true),
		NetworkInterface:          getEnvString("NETWORK_INTERFACE", "eth0"),
	}

	if config.NodeName == "" {
		return config, fmt.Errorf("NODE_NAME must be set via the Kubernetes Downward API (spec.nodeName)")
	}

	if config.NetworkWorkerInterval <= 0 {
		return config, fmt.Errorf("NETWORK_WORKER_INTERVAL_MS must be greater than zero")
	}

	if config.NetworkBurstBytes <= 0 {
		return config, fmt.Errorf("NETWORK_BURST_BYTES must be greater than zero")
	}

	return config, nil
}

func getEnvFloat(key string, defaultValue float64) float64 {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseFloat(value, 64); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) bool {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func getEnvString(key string, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func (rb *ResourceBurner) getNodeMetrics(ctx context.Context) (*metricsv1beta1.NodeMetrics, error) {
	nodeMetrics, err := rb.metricsClient.MetricsV1beta1().NodeMetricses().Get(ctx, rb.config.NodeName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get node metrics: %v", err)
	}
	return nodeMetrics, nil
}

func (rb *ResourceBurner) getCurrentUtilization(ctx context.Context) (cpuPercent, memoryPercent float64, err error) {
	nodeMetrics, err := rb.getNodeMetrics(ctx)
	if err != nil {
		return 0, 0, err
	}

	// Get node capacity
	node, err := rb.k8sClient.CoreV1().Nodes().Get(ctx, rb.config.NodeName, metav1.GetOptions{})
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get node info: %v", err)
	}

	cpuCapacity := node.Status.Capacity.Cpu().MilliValue()
	memoryCapacity := node.Status.Capacity.Memory().Value()

	cpuUsage := nodeMetrics.Usage.Cpu().MilliValue()
	memoryUsage := nodeMetrics.Usage.Memory().Value()

	cpuPercent = float64(cpuUsage) / float64(cpuCapacity) * 100
	memoryPercent = float64(memoryUsage) / float64(memoryCapacity) * 100

	return cpuPercent, memoryPercent, nil
}

type scaleState struct {
	lastAction time.Time
	scalingUp  bool
}

func (s scaleState) canAct(now time.Time, upDelay, downDelay time.Duration) bool {
	if s.lastAction.IsZero() {
		return true
	}
	if s.scalingUp {
		return now.Sub(s.lastAction) >= upDelay
	}
	return now.Sub(s.lastAction) >= downDelay
}

func cpuWorkerStepPercent(numCPU int) float64 {
	if numCPU <= 0 {
		numCPU = 1
	}
	perWorker := 100.0 / float64(numCPU)
	if perWorker < 20.0 {
		return 20.0
	}
	return perWorker
}

func (rb *ResourceBurner) adjustCPULoad(targetUtilization, currentUtilization float64) {
	rb.adjustCPULoadForCPUs(targetUtilization, currentUtilization, runtime.NumCPU())
}

func (rb *ResourceBurner) adjustCPULoadForCPUs(targetUtilization, currentUtilization float64, numCPU int) {
	rb.cpuMutex.Lock()
	defer rb.cpuMutex.Unlock()

	if numCPU <= 0 {
		numCPU = 1
	}

	utilizationDiff := targetUtilization - currentUtilization
	maxWorkers := numCPU * 2
	step := cpuWorkerStepPercent(numCPU)

	if utilizationDiff > 10 && rb.cpuWorkers < maxWorkers {
		// Scale up CPU workers proportionally to host CPU count
		newWorkers := minInt(int(math.Ceil(utilizationDiff/step)), maxWorkers-rb.cpuWorkers)
		for i := 0; i < newWorkers; i++ {
			stopChan := make(chan bool, 1)
			rb.stopChannels = append(rb.stopChannels, stopChan)
			go rb.cpuWorker(stopChan)
			rb.cpuWorkers++
		}
		log.Printf("Scaled up CPU workers to %d (utilization: %.1f%%, target: %.1f%%)",
			rb.cpuWorkers, currentUtilization, targetUtilization)

	} else if utilizationDiff < -10 && rb.cpuWorkers > 0 {
		// Scale down CPU workers proportionally to host CPU count
		workersToStop := minInt(rb.cpuWorkers, int(math.Ceil(-utilizationDiff/step)))
		for i := 0; i < workersToStop && len(rb.stopChannels) > 0; i++ {
			// Stop the last worker
			lastIdx := len(rb.stopChannels) - 1
			rb.stopChannels[lastIdx] <- true
			rb.stopChannels = rb.stopChannels[:lastIdx]
			rb.cpuWorkers--
		}
		log.Printf("Scaled down CPU workers to %d (utilization: %.1f%%, target: %.1f%%)",
			rb.cpuWorkers, currentUtilization, targetUtilization)
	}
}

func (rb *ResourceBurner) adjustMemoryLoad(targetUtilization, currentUtilization float64) {
	rb.memoryMutex.Lock()
	defer rb.memoryMutex.Unlock()

	utilizationDiff := targetUtilization - currentUtilization

	if utilizationDiff > 10 {
		// Scale up memory usage
		currentSizeMB := int64(len(rb.memoryData) / 1024 / 1024)
		additionalMB := int64(utilizationDiff * 10) // Rough estimation
		newSizeMB := currentSizeMB + additionalMB
		if newSizeMB > rb.config.MaxMemoryMB {
			newSizeMB = rb.config.MaxMemoryMB
		}

		if newSizeMB > currentSizeMB {
			newData := make([]byte, newSizeMB*1024*1024)
			copy(newData, rb.memoryData)

			// Fill new memory with random data
			for i := len(rb.memoryData); i < len(newData); i++ {
				newData[i] = byte(rand.Intn(256))
			}

			rb.memoryData = newData
			log.Printf("Scaled up memory to %d MB (utilization: %.1f%%, target: %.1f%%)",
				newSizeMB, currentUtilization, targetUtilization)
		}

	} else if utilizationDiff < -10 && len(rb.memoryData) > 0 {
		// Scale down memory usage
		currentSizeMB := int64(len(rb.memoryData) / 1024 / 1024)
		reductionMB := int64(-utilizationDiff * 10) // Rough estimation
		newSizeMB := currentSizeMB - reductionMB
		if newSizeMB < 0 {
			newSizeMB = 0
		}

		if newSizeMB < currentSizeMB {
			if newSizeMB == 0 {
				rb.memoryData = make([]byte, 0)
			} else {
				rb.memoryData = rb.memoryData[:newSizeMB*1024*1024]
			}
			log.Printf("Scaled down memory to %d MB (utilization: %.1f%%, target: %.1f%%)",
				newSizeMB, currentUtilization, targetUtilization)
		}
	}
}

func (rb *ResourceBurner) cpuWorker(stopChan chan bool) {
	for {
		select {
		case <-stopChan:
			return
		default:
			// CPU intensive work
			key := rnd(32)
			decrypt(key, encrypt(key, key))
		}
	}
}

// Network worker to generate network traffic
func (rb *ResourceBurner) networkWorker(stopChan chan bool) {
	for {
		select {
		case <-stopChan:
			return
		default:
			// Generate network traffic by creating connections and sending data
			if err := rb.generateNetworkTraffic(); err != nil {
				rb.logNetworkError(err)
			}
			time.Sleep(rb.config.NetworkWorkerInterval)
		}
	}
}

func (rb *ResourceBurner) generateNetworkTraffic() error {
	localIP, broadcastIP, mtu, err := getInterfaceIPv4AndBroadcastAndMTU(rb.config.NetworkInterface)
	if err != nil {
		return err
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: localIP, Port: 0})
	if err != nil {
		return fmt.Errorf("failed to listen for network traffic generation: %v", err)
	}
	defer conn.Close()

	if err := enableUDPBroadcast(conn); err != nil {
		return fmt.Errorf("failed to enable UDP broadcast: %v", err)
	}

	if err := conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond)); err != nil {
		return fmt.Errorf("failed to set UDP write deadline: %v", err)
	}

	destination := &net.UDPAddr{IP: broadcastIP, Port: 9}
	payloadSize, packetCount := calculateNetworkBurstProfile(mtu, rb.config.NetworkBurstBytes)
	payload := make([]byte, payloadSize)
	if _, err := crand.Read(payload); err != nil {
		return fmt.Errorf("failed to populate network payload: %v", err)
	}

	for i := 0; i < packetCount; i++ {
		if _, err := conn.WriteToUDP(payload, destination); err != nil {
			return fmt.Errorf("failed to send UDP broadcast to %s on %s: %v", destination.IP.String(), rb.config.NetworkInterface, err)
		}
	}

	return nil
}

func (rb *ResourceBurner) getNetworkUtilization() (float64, error) {
	totalBytes, err := readInterfaceTotalBytes(rb.config.NetworkInterface)
	if err != nil {
		return 0, err
	}

	now := time.Now()

	rb.networkRateMu.Lock()
	defer rb.networkRateMu.Unlock()

	if rb.lastNetworkAt.IsZero() {
		rb.lastNetworkAt = now
		rb.lastNetworkTxRx = totalBytes
		return 0, nil
	}

	elapsed := now.Sub(rb.lastNetworkAt)
	deltaBytes := totalBytes - rb.lastNetworkTxRx

	rb.lastNetworkAt = now
	rb.lastNetworkTxRx = totalBytes

	return calculateNetworkUtilizationMbps(deltaBytes, elapsed), nil
}

func readInterfaceTotalBytes(interfaceName string) (int64, error) {
	data, err := os.ReadFile(procNetDevPath)
	if err != nil {
		return 0, fmt.Errorf("failed to read %s: %v", procNetDevPath, err)
	}

	return parseInterfaceTotalBytes(string(data), interfaceName)
}

func parseInterfaceTotalBytes(procNetDev, interfaceName string) (int64, error) {
	for _, rawLine := range strings.Split(procNetDev, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.Contains(line, ":") {
			continue
		}

		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}

		iface := strings.TrimSpace(parts[0])
		if iface != interfaceName {
			continue
		}

		fields := strings.Fields(parts[1])
		if len(fields) < 9 {
			return 0, fmt.Errorf("unexpected format for interface %q in %s", interfaceName, procNetDevPath)
		}

		rxBytes, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("failed to parse rx bytes for interface %q: %v", interfaceName, err)
		}

		txBytes, err := strconv.ParseInt(fields[8], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("failed to parse tx bytes for interface %q: %v", interfaceName, err)
		}

		return rxBytes + txBytes, nil
	}

	return 0, fmt.Errorf("network interface %q not found in %s", interfaceName, procNetDevPath)
}

func calculateNetworkUtilizationMbps(deltaBytes int64, elapsed time.Duration) float64 {
	if deltaBytes <= 0 || elapsed <= 0 {
		return 0
	}

	return (float64(deltaBytes) * 8) / elapsed.Seconds() / 1_000_000
}

func calculateNetworkBurstProfile(mtu int, desiredBytes int) (payloadSize int, packetCount int) {
	payloadSize = defaultNetworkBurstPayloadSize
	if mtu > udpIPv4HeaderSize {
		payloadSize = mtu - udpIPv4HeaderSize
	}

	if payloadSize > maxUDPIPv4PayloadSize {
		payloadSize = maxUDPIPv4PayloadSize
	}

	packetCount = int(math.Ceil(float64(desiredBytes) / float64(payloadSize)))
	if packetCount < 1 {
		packetCount = 1
	}

	return payloadSize, packetCount
}

func (rb *ResourceBurner) logNetworkError(err error) {
	if err == nil {
		return
	}

	msg := err.Error()
	now := time.Now()

	rb.networkErrorMu.Lock()
	defer rb.networkErrorMu.Unlock()

	if msg == rb.lastNetworkErr && now.Sub(rb.lastNetworkLog) < networkErrorLogInterval {
		return
	}

	rb.lastNetworkErr = msg
	rb.lastNetworkLog = now
	log.Printf("Failed to generate network traffic on %s: %v", rb.config.NetworkInterface, err)
}

func getInterfaceIPv4AndBroadcastAndMTU(interfaceName string) (net.IP, net.IP, int, error) {
	iface, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to get network interface %q: %v", interfaceName, err)
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("failed to list addresses for interface %q: %v", interfaceName, err)
	}

	for _, addr := range addrs {
		ipNet, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}

		ip4 := ipNet.IP.To4()
		if ip4 == nil || ip4.IsLoopback() {
			continue
		}

		if len(ipNet.Mask) != net.IPv4len {
			continue
		}

		broadcast := make(net.IP, net.IPv4len)
		for i := 0; i < net.IPv4len; i++ {
			broadcast[i] = ip4[i] | ^ipNet.Mask[i]
		}

		return ip4, broadcast, iface.MTU, nil
	}

	return nil, nil, 0, fmt.Errorf("interface %q does not have a usable IPv4 address", interfaceName)
}

func enableUDPBroadcast(conn *net.UDPConn) error {
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return err
	}

	var controlErr error
	if err := rawConn.Control(func(fd uintptr) {
		controlErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	}); err != nil {
		return err
	}

	return controlErr
}

// CPU percentile tracking functions
func (rb *ResourceBurner) addCPUSample(cpuPercent float64) {
	rb.cpuSampleMutex.Lock()
	defer rb.cpuSampleMutex.Unlock()

	rb.cpuSamples = append(rb.cpuSamples, cpuPercent)

	// Keep only last 100 samples (about 50 minutes with 30s intervals)
	if len(rb.cpuSamples) > 100 {
		rb.cpuSamples = rb.cpuSamples[1:]
	}
}

func (rb *ResourceBurner) getCPU95thPercentile() float64 {
	rb.cpuSampleMutex.RLock()
	defer rb.cpuSampleMutex.RUnlock()

	if len(rb.cpuSamples) == 0 {
		return 0
	}

	// Copy samples to avoid modifying original
	samples := make([]float64, len(rb.cpuSamples))
	copy(samples, rb.cpuSamples)

	sort.Float64s(samples)

	// Calculate 95th percentile
	index := int(math.Ceil(0.95*float64(len(samples)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(samples) {
		index = len(samples) - 1
	}

	return samples[index]
}

func (rb *ResourceBurner) adjustNetworkLoad(targetMbps, currentMbps float64) {
	rb.networkMutex.Lock()
	defer rb.networkMutex.Unlock()

	utilizationDiff := targetMbps - currentMbps
	maxWorkers := 5 // Limit network workers to prevent overwhelming the system

	if utilizationDiff > 5 && rb.networkWorkers < maxWorkers {
		// Scale up network workers
		newWorkers := minInt(int(utilizationDiff/10)+1, maxWorkers-rb.networkWorkers)
		for i := 0; i < newWorkers; i++ {
			stopChan := make(chan bool, 1)
			rb.networkStopChans = append(rb.networkStopChans, stopChan)
			go rb.networkWorker(stopChan)
			rb.networkWorkers++
		}
		log.Printf("Scaled up network workers to %d (utilization: %.1f Mbps, target: %.1f Mbps)",
			rb.networkWorkers, currentMbps, targetMbps)

	} else if utilizationDiff < -5 && rb.networkWorkers > 0 {
		// Scale down network workers
		workersToStop := minInt(rb.networkWorkers, int(-utilizationDiff/10)+1)
		for i := 0; i < workersToStop && len(rb.networkStopChans) > 0; i++ {
			lastIdx := len(rb.networkStopChans) - 1
			rb.networkStopChans[lastIdx] <- true
			rb.networkStopChans = rb.networkStopChans[:lastIdx]
			rb.networkWorkers--
		}
		log.Printf("Scaled down network workers to %d (utilization: %.1f Mbps, target: %.1f Mbps)",
			rb.networkWorkers, currentMbps, targetMbps)
	}
}

func (rb *ResourceBurner) memoryWorker() {
	for {
		rb.memoryMutex.RLock()
		if len(rb.memoryData) > 0 {
			// Touch memory to prevent swapping
			for i := 0; i < len(rb.memoryData); i += 4096 {
				rb.memoryData[i] = byte(rand.Intn(256))
			}
		}
		rb.memoryMutex.RUnlock()
		time.Sleep(1 * time.Second)
	}
}

func (rb *ResourceBurner) monitor(ctx context.Context) {
	ticker := time.NewTicker(rb.config.MonitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cpuUtil, memUtil, err := rb.getCurrentUtilization(ctx)
			if err != nil {
				log.Printf("Failed to get utilization metrics: %v", err)
				continue
			}

			// Add CPU sample for percentile tracking
			rb.addCPUSample(cpuUtil)
			cpu95th := rb.getCPU95thPercentile()

			// Get network utilization
			networkUtil, err := rb.getNetworkUtilization()
			if err != nil {
				log.Printf("Failed to get network utilization: %v", err)
				networkUtil = 0
			}

			log.Printf("Current utilization - CPU: %.1f%% (95th: %.1f%%), Memory: %.1f%%, Network: %.1f Mbps, Workers: %d/%d, Memory: %d MB",
				cpuUtil, cpu95th, memUtil, networkUtil, rb.cpuWorkers, rb.networkWorkers, len(rb.memoryData)/1024/1024)

			rb.reconcile(time.Now(), cpuUtil, cpu95th, memUtil, networkUtil)
		}
	}
}

func (rb *ResourceBurner) reconcile(now time.Time, cpuUtil, cpu95th, memUtil, networkUtil float64) {
	rb.reconcileCPU(now, cpuUtil, cpu95th)
	rb.reconcileMemory(now, memUtil)
	rb.reconcileNetwork(now, networkUtil)
}

func (rb *ResourceBurner) reconcileCPU(now time.Time, cpuUtil, cpu95th float64) {
	if !rb.cpuScale.canAct(now, rb.config.ScaleUpDelay, rb.config.ScaleDownDelay) {
		return
	}

	// 1. Enforce OCI minimum requirement: CPU 95th percentile must stay above MinCPUUtilization
	if cpu95th < rb.config.MinCPUUtilization {
		log.Printf("⚠️  CPU 95th percentile (%.1f%%) below minimum requirement (%.1f%%) - scaling up",
			cpu95th, rb.config.MinCPUUtilization)
		rb.adjustCPULoad(rb.config.MinCPUUtilization+10, cpuUtil)
		rb.cpuScale = scaleState{lastAction: now, scalingUp: true}
		return
	}

	// 2. Minimum 95th percentile is met: scale down if above target, or scale up only if target > min
	if cpuUtil > rb.config.TargetCPUUtilization+10 && rb.cpuWorkers > 0 {
		rb.adjustCPULoad(rb.config.TargetCPUUtilization, cpuUtil)
		rb.cpuScale = scaleState{lastAction: now, scalingUp: false}
	} else if rb.config.TargetCPUUtilization > rb.config.MinCPUUtilization && cpuUtil < rb.config.TargetCPUUtilization-10 {
		rb.adjustCPULoad(rb.config.TargetCPUUtilization, cpuUtil)
		rb.cpuScale = scaleState{lastAction: now, scalingUp: true}
	}
}

func (rb *ResourceBurner) reconcileMemory(now time.Time, memUtil float64) {
	if !rb.config.EnableMemoryUtilization {
		return
	}
	if !rb.memoryScale.canAct(now, rb.config.ScaleUpDelay, rb.config.ScaleDownDelay) {
		return
	}

	if memUtil < rb.config.MinMemoryUtilization {
		log.Printf("⚠️  Memory utilization (%.1f%%) below minimum requirement (%.1f%%) - scaling up",
			memUtil, rb.config.MinMemoryUtilization)
		rb.adjustMemoryLoad(rb.config.MinMemoryUtilization+10, memUtil)
		rb.memoryScale = scaleState{lastAction: now, scalingUp: true}
		return
	}

	if abs(memUtil-rb.config.TargetMemoryUtilization) > 10 {
		rb.adjustMemoryLoad(rb.config.TargetMemoryUtilization, memUtil)
		rb.memoryScale = scaleState{
			lastAction: now,
			scalingUp:  memUtil < rb.config.TargetMemoryUtilization,
		}
	}
}

func (rb *ResourceBurner) reconcileNetwork(now time.Time, networkUtil float64) {
	if rb.config.MinNetworkUtilizationMbps <= 0 {
		return
	}
	if !rb.networkScale.canAct(now, rb.config.ScaleUpDelay, rb.config.ScaleDownDelay) {
		return
	}

	if networkUtil < rb.config.MinNetworkUtilizationMbps {
		log.Printf("⚠️  Network utilization (%.1f Mbps) below minimum requirement (%.1f Mbps) - scaling up",
			networkUtil, rb.config.MinNetworkUtilizationMbps)
		rb.adjustNetworkLoad(rb.config.MinNetworkUtilizationMbps+5, networkUtil)
		rb.networkScale = scaleState{lastAction: now, scalingUp: true}
		return
	}

	if abs(networkUtil-rb.config.MinNetworkUtilizationMbps) > 5 {
		rb.adjustNetworkLoad(rb.config.MinNetworkUtilizationMbps, networkUtil)
		rb.networkScale = scaleState{
			lastAction: now,
			scalingUp:  networkUtil < rb.config.MinNetworkUtilizationMbps,
		}
	}
}

func (rb *ResourceBurner) Run(ctx context.Context) error {
	log.Printf("🔥 Starting dynamic resource burner on node %s", rb.config.NodeName)
	log.Printf("📊 Target utilization - CPU: %.1f%%, Memory: %.1f%%",
		rb.config.TargetCPUUtilization, rb.config.TargetMemoryUtilization)
	log.Printf("⚠️  MINIMUM REQUIREMENTS - CPU 95th percentile: >%.1f%%, Memory: >%.1f%%, Network: >%.1f Mbps",
		rb.config.MinCPUUtilization, rb.config.MinMemoryUtilization, rb.config.MinNetworkUtilizationMbps)
	log.Printf("🌐 Network interface: %s, Memory utilization enabled: %v",
		rb.config.NetworkInterface, rb.config.EnableMemoryUtilization)

	// Start memory worker
	go rb.memoryWorker()

	// Start monitoring
	rb.monitor(ctx)

	return nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func main() {
	// Create context with cancellation for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle shutdown signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGTERM, syscall.SIGINT)

	burner, err := NewResourceBurner()
	if err != nil {
		log.Fatalf("Failed to create resource burner: %v", err)
	}

	// Start resource burner in goroutine
	errChan := make(chan error, 1)
	go func() {
		errChan <- burner.Run(ctx)
	}()

	// Wait for shutdown signal or error
	select {
	case <-sigChan:
		log.Printf("🛑 Received shutdown signal, gracefully stopping...")
		cancel()

		// Give some time for graceful cleanup
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()

		// Stop CPU workers gracefully
		burner.cpuMutex.Lock()
		log.Printf("Stopping %d CPU workers...", len(burner.stopChannels))
		for _, stopChan := range burner.stopChannels {
			select {
			case stopChan <- true:
			case <-shutdownCtx.Done():
			}
		}
		burner.stopChannels = nil
		burner.cpuWorkers = 0
		burner.cpuMutex.Unlock()

		// Stop network workers gracefully
		burner.networkMutex.Lock()
		log.Printf("Stopping %d network workers...", len(burner.networkStopChans))
		for _, stopChan := range burner.networkStopChans {
			select {
			case stopChan <- true:
			case <-shutdownCtx.Done():
			}
		}
		burner.networkStopChans = nil
		burner.networkWorkers = 0
		burner.networkMutex.Unlock()

		// Release memory
		burner.memoryMutex.Lock()
		log.Printf("Releasing %d MB of allocated memory...", len(burner.memoryData)/1024/1024)
		burner.memoryData = nil
		burner.memoryMutex.Unlock()

		log.Printf("✅ Graceful shutdown completed")

	case err := <-errChan:
		if err != nil {
			log.Fatalf("Resource burner failed: %v", err)
		}
	}
}
