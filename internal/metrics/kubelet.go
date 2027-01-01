package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/rest"
	"k8s.io/metrics/pkg/apis/metrics/v1beta1"
)

const (
	// ponytail: the default kubelet port; read it from the node's status if
	// someone runs kubelets on another one.
	kubeletPort = "10250"

	// scrapeTimeout bounds how long an unreachable node holds up the checks
	// of the pods on other nodes.
	scrapeTimeout = 3 * time.Second

	// scrapeMaxAge lets all pods of a node share one scrape per check.
	scrapeMaxAge = 2 * time.Second

	// nodeIdleTimeout is when a node nobody asked about is forgotten.
	nodeIdleTimeout = 10 * time.Minute
)

// KubeletCollector reads pod usage from the kubelets instead of from
// metrics-server, which passes on the same numbers later.
//
// It needs "get" on nodes/metrics. It does not go through the API server's
// node proxy, because nodes/proxy also allows running commands in any pod.
type KubeletCollector struct {
	client *http.Client
	port   string
	now    func() time.Time

	mu    sync.Mutex
	nodes map[string]*nodeUsage // by node IP
}

type nodeUsage struct {
	lastUsed time.Time // guarded by KubeletCollector.mu

	mu         sync.Mutex // held while scraping, so that callers share the result
	scraped    time.Time
	err        error
	containers map[containerKey]containerUsage
}

type containerKey struct{ namespace, pod, container string }

type containerUsage struct {
	cpuSeconds float64 // counter
	cpuTime    time.Time
	cores      float64 // between the last two readings; 0 until there are two
	memory     float64
}

// NewKubeletCollector creates a collector that authenticates to the kubelets
// with the credentials in config. insecureTLS skips verifying their serving
// certificates, which are self-signed on some clusters (kubeadm, kind).
func NewKubeletCollector(config *rest.Config, insecureTLS bool) (*KubeletCollector, error) {
	config = rest.CopyConfig(config)
	if insecureTLS {
		config.Insecure = true
		config.CAFile, config.CAData = "", nil
	}
	config.Timeout = scrapeTimeout
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, err
	}
	// The transport adds the token to every request, so following a redirect
	// would hand it to wherever a node points.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &KubeletCollector{client: client, port: kubeletPort, now: time.Now, nodes: map[string]*nodeUsage{}}, nil
}

// GetPodMetrics returns the pod's usage. CPU usage needs two readings, so it
// is 0 the first time; memory usage is right from the start.
func (c *KubeletCollector) GetPodMetrics(ctx context.Context, namespace, podName string, pod *corev1.Pod) (*PodMetrics, error) {
	ip := pod.Status.HostIP
	if ip == "" {
		return nil, errors.New("failed to get pod metrics: the pod has no node IP")
	}
	node := c.node(ip)
	node.mu.Lock()
	defer node.mu.Unlock()
	if node.scraped.IsZero() || c.now().Sub(node.scraped) >= scrapeMaxAge {
		node.err = c.scrape(ctx, ip, node)
		node.scraped = c.now()
	}
	if node.err != nil {
		return nil, fmt.Errorf("failed to get pod metrics from the kubelet on %s: %w", ip, node.err)
	}

	usage := &v1beta1.PodMetrics{}
	for key, u := range node.containers {
		if key.namespace == namespace && key.pod == podName {
			usage.Containers = append(usage.Containers, v1beta1.ContainerMetrics{Name: key.container, Usage: corev1.ResourceList{
				corev1.ResourceCPU:    *resource.NewMilliQuantity(int64(u.cores*1000), resource.DecimalSI),
				corev1.ResourceMemory: *resource.NewQuantity(int64(u.memory), resource.BinarySI),
			}})
		}
	}
	if len(usage.Containers) == 0 {
		return nil, fmt.Errorf("failed to get pod metrics: the kubelet on %s does not report the pod", ip)
	}
	return calculateMetrics(pod, usage)
}

func (c *KubeletCollector) node(ip string) *nodeUsage {
	c.mu.Lock()
	defer c.mu.Unlock()
	node := c.nodes[ip]
	if node == nil {
		for other, n := range c.nodes {
			if c.now().Sub(n.lastUsed) > nodeIdleTimeout {
				delete(c.nodes, other)
			}
		}
		node = &nodeUsage{}
		c.nodes[ip] = node
	}
	node.lastUsed = c.now()
	return node
}

// scrape updates the usage of all containers on a node.
func (c *KubeletCollector) scrape(ctx context.Context, ip string, node *nodeUsage) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+net.JoinHostPort(ip, c.port)+"/metrics/resource", nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		return err
	}

	containers := map[containerKey]containerUsage{}
	for _, m := range families["container_cpu_usage_seconds_total"].GetMetric() {
		key := keyOf(m)
		u := containerUsage{cpuSeconds: m.GetCounter().GetValue(), cpuTime: time.UnixMilli(m.GetTimestampMs())}
		if last, ok := node.containers[key]; ok {
			switch {
			case !u.cpuTime.After(last.cpuTime):
				u = last // the kubelet has no newer reading yet
			case u.cpuSeconds >= last.cpuSeconds: // else the container restarted
				u.cores = (u.cpuSeconds - last.cpuSeconds) / u.cpuTime.Sub(last.cpuTime).Seconds()
			}
		}
		containers[key] = u
	}
	for _, m := range families["container_memory_working_set_bytes"].GetMetric() {
		u := containers[keyOf(m)]
		u.memory = m.GetGauge().GetValue()
		containers[keyOf(m)] = u
	}
	node.containers = containers
	return nil
}

func keyOf(m *dto.Metric) containerKey {
	var key containerKey
	for _, label := range m.GetLabel() {
		switch label.GetName() {
		case "namespace":
			key.namespace = label.GetValue()
		case "pod":
			key.pod = label.GetValue()
		case "container":
			key.container = label.GetValue()
		}
	}
	return key
}
