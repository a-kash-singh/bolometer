package metrics

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsv "k8s.io/metrics/pkg/client/clientset/versioned"
)

func TestCheckThresholds(t *testing.T) {
	tests := []struct {
		name           string
		cpuPercent     float64
		memPercent     float64
		cpuThreshold   int
		memThreshold   int
		expectExceeded bool
		expectReason   string
	}{
		{
			name:           "CPU exceeds threshold",
			cpuPercent:     85,
			memPercent:     50,
			cpuThreshold:   80,
			memThreshold:   90,
			expectExceeded: true,
			expectReason:   "CPU",
		},
		{
			name:           "Memory exceeds threshold",
			cpuPercent:     50,
			memPercent:     95,
			cpuThreshold:   80,
			memThreshold:   90,
			expectExceeded: true,
			expectReason:   "Memory",
		},
		{
			name:           "Both within thresholds",
			cpuPercent:     70,
			memPercent:     80,
			cpuThreshold:   80,
			memThreshold:   90,
			expectExceeded: false,
		},
		{
			name:           "Both exceed thresholds",
			cpuPercent:     90,
			memPercent:     95,
			cpuThreshold:   80,
			memThreshold:   90,
			expectExceeded: true,
			expectReason:   "CPU",
		},
		{
			name:           "Exactly at threshold",
			cpuPercent:     80,
			memPercent:     90,
			cpuThreshold:   80,
			memThreshold:   90,
			expectExceeded: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pm := &PodMetrics{
				CPUUsagePercent:    tt.cpuPercent,
				MemoryUsagePercent: tt.memPercent,
			}

			exceeded, reason := pm.CheckThresholds(tt.cpuThreshold, tt.memThreshold)

			if exceeded != tt.expectExceeded {
				t.Errorf("expected exceeded=%v, got %v", tt.expectExceeded, exceeded)
			}

			if tt.expectExceeded && tt.expectReason != "" {
				if !strings.HasPrefix(reason, tt.expectReason) {
					t.Errorf("reason %q does not name %s", reason, tt.expectReason)
				}
			}
		})
	}
}

func list(cpu, memory string) corev1.ResourceList {
	l := corev1.ResourceList{}
	if cpu != "" {
		l[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if memory != "" {
		l[corev1.ResourceMemory] = resource.MustParse(memory)
	}
	return l
}

// Usage is the sum over all containers, as a percentage of the summed
// requests. These numbers decide when a pod is profiled.
func TestGetPodMetrics(t *testing.T) {
	tests := []struct {
		name            string
		usage, requests []corev1.ResourceList
		wantCPU         float64
		wantMemory      float64
		wantMissing     []string
	}{
		{"one container", []corev1.ResourceList{list("500m", "256Mi")}, []corev1.ResourceList{list("1", "1Gi")}, 50, 25, nil},
		{"above the request", []corev1.ResourceList{list("3", "1Gi")}, []corev1.ResourceList{list("2", "512Mi")}, 150, 200, nil},
		{"containers are summed", []corev1.ResourceList{list("300m", "100Mi"), list("100m", "100Mi")},
			[]corev1.ResourceList{list("500m", "300Mi"), list("300m", "100Mi")}, 50, 50, nil},
		{"no cpu request", []corev1.ResourceList{list("500m", "256Mi")}, []corev1.ResourceList{list("", "512Mi")}, 0, 50, []string{"cpu"}},
		{"zero requests", []corev1.ResourceList{list("500m", "256Mi")}, []corev1.ResourceList{list("0", "0")}, 0, 0, []string{"cpu", "memory"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{}
			for _, r := range tt.requests {
				pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Resources: corev1.ResourceRequirements{Requests: r}})
			}
			reply := v1beta1.PodMetrics{TypeMeta: metav1.TypeMeta{APIVersion: "metrics.k8s.io/v1beta1", Kind: "PodMetrics"}}
			for _, u := range tt.usage {
				reply.Containers = append(reply.Containers, v1beta1.ContainerMetrics{Usage: u})
			}
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				if want := "/apis/metrics.k8s.io/v1beta1/namespaces/shop/pods/app-0"; r.URL.Path != want {
					t.Errorf("requested %s, want %s", r.URL.Path, want)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(reply)
			})

			got, err := c.GetPodMetrics(context.Background(), "shop", "app-0", pod)
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(got.CPUUsagePercent-tt.wantCPU) > 0.01 || math.Abs(got.MemoryUsagePercent-tt.wantMemory) > 0.01 {
				t.Errorf("cpu %.2f%%, memory %.2f%%; want %.2f%%, %.2f%%", got.CPUUsagePercent, got.MemoryUsagePercent, tt.wantCPU, tt.wantMemory)
			}
			if missing := MissingRequests(pod); !reflect.DeepEqual(missing, tt.wantMissing) {
				t.Errorf("MissingRequests = %v, want %v", missing, tt.wantMissing)
			}
		})
	}
}

// Without metrics there must be an error, not 0% usage.
func TestGetPodMetrics_Unavailable(t *testing.T) {
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	if got, err := c.GetPodMetrics(context.Background(), "shop", "app-0", &corev1.Pod{}); err == nil {
		t.Errorf("got %+v and no error", got)
	}
}

func newTestCollector(t *testing.T, h http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	client, err := metricsv.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return NewCollector(client)
}
