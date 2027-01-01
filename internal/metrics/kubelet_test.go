package metrics

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
)

type fakeKubelet struct {
	*KubeletCollector
	t        *testing.T
	pod      *corev1.Pod
	body     string
	redirect string
	requests int
	clock    time.Time
}

func newFakeKubelet(t *testing.T) *fakeKubelet {
	t.Helper()
	f := &fakeKubelet{t: t, clock: time.Unix(1000, 0)}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests++
		if r.URL.Path != "/metrics/resource" || r.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.redirect != "" {
			http.Redirect(w, r, f.redirect, http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	c, err := NewKubeletCollector(&rest.Config{BearerToken: "secret"}, true)
	if err != nil {
		t.Fatal(err)
	}
	c.port = u.Port()
	c.now = func() time.Time { return f.clock }
	f.KubeletCollector = c
	f.pod = &corev1.Pod{Status: corev1.PodStatus{HostIP: u.Hostname()}}
	f.pod.Spec.Containers = []corev1.Container{{Resources: corev1.ResourceRequirements{Requests: list("500m", "100Mi")}}}
	return f
}

// report sets what the kubelet says: the CPU seconds of two containers, read
// at second at, and 50Mi of memory in all.
func (f *fakeKubelet) report(app, sidecar float64, at int) {
	f.body = fmt.Sprintf(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{container="app",namespace="shop",pod="app-0"} %[1]g %[3]d
container_cpu_usage_seconds_total{container="sidecar",namespace="shop",pod="app-0"} %[2]g %[3]d
container_cpu_usage_seconds_total{container="app",namespace="other",pod="app-0"} 99999 %[3]d
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{container="app",namespace="shop",pod="app-0"} 41943040 %[3]d
container_memory_working_set_bytes{container="sidecar",namespace="shop",pod="app-0"} 10485760 %[3]d
`, app, sidecar, at*1000)
}

func (f *fakeKubelet) expect(step string, cpu, memory float64) {
	f.t.Helper()
	got, err := f.GetPodMetrics(context.Background(), "shop", "app-0", f.pod)
	if err != nil {
		f.t.Fatalf("%s: %v", step, err)
	}
	if math.Abs(got.CPUUsagePercent-cpu) > 0.5 || math.Abs(got.MemoryUsagePercent-memory) > 0.5 {
		f.t.Errorf("%s: cpu %.1f%%, memory %.1f%%; want %.1f%%, %.1f%%", step, got.CPUUsagePercent, got.MemoryUsagePercent, cpu, memory)
	}
}

// CPU usage is the increase of the counters between two kubelet readings.
func TestKubelet_Usage(t *testing.T) {
	f := newFakeKubelet(t)
	f.report(10, 1, 100)
	f.expect("first reading", 0, 50)

	f.clock = f.clock.Add(10 * time.Second)
	f.report(13, 2, 110) // 4 CPU seconds in 10 seconds, of 0.5 cores requested
	f.expect("second reading", 80, 50)

	f.clock = f.clock.Add(5 * time.Second)
	f.expect("no newer reading", 80, 50)

	f.clock = f.clock.Add(5 * time.Second)
	f.report(0.5, 3, 120) // app restarted, so only the sidecar counts
	f.expect("container restarted", 20, 50)

	f.clock = f.clock.Add(10 * time.Second)
	f.report(5.5, 3, 130)
	f.expect("after the restart", 100, 50)
}

// Pods on a node share a scrape, also a failed one: with a timeout for each
// pod, a dead node would hold up all the others.
func TestKubelet_OneScrapePerNode(t *testing.T) {
	f := newFakeKubelet(t)
	for _, body := range []string{"", "not metrics"} {
		f.report(1, 1, 100)
		if body != "" {
			f.body = body
		}
		f.requests = 0
		f.clock = f.clock.Add(time.Minute)
		for range 3 {
			if _, err := f.GetPodMetrics(context.Background(), "shop", "app-0", f.pod); (err != nil) != (body != "") {
				t.Errorf("body %q: err = %v", body, err)
			}
		}
		if f.requests != 1 {
			t.Errorf("body %q: %d requests, want 1", body, f.requests)
		}
	}
}

// Missing data is an error, not 0% usage.
func TestKubelet_Errors(t *testing.T) {
	f := newFakeKubelet(t)
	f.report(1, 1, 100)
	if _, err := f.GetPodMetrics(context.Background(), "shop", "gone", f.pod); err == nil {
		t.Error("no error for a pod the kubelet does not report")
	}
	if _, err := f.GetPodMetrics(context.Background(), "shop", "app-0", &corev1.Pod{}); err == nil {
		t.Error("no error for a pod without a node")
	}
}

// The token must not follow a redirect to another server.
func TestKubelet_RedirectDoesNotLeakToken(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer other.Close()
	f := newFakeKubelet(t)
	f.redirect = other.URL
	if _, err := f.GetPodMetrics(context.Background(), "shop", "app-0", f.pod); err == nil || leaked {
		t.Errorf("err = %v, other server contacted: %v", err, leaked)
	}
}

// Without insecureTLS an unknown certificate is refused.
func TestKubelet_VerifiesCertificate(t *testing.T) {
	f := newFakeKubelet(t)
	c, err := NewKubeletCollector(&rest.Config{BearerToken: "secret"}, false)
	if err != nil {
		t.Fatal(err)
	}
	c.port = f.port
	if _, err := c.GetPodMetrics(context.Background(), "shop", "app-0", f.pod); err == nil || f.requests != 0 {
		t.Errorf("err = %v after %d requests", err, f.requests)
	}
}

func TestKubelet_ForgetsIdleNodes(t *testing.T) {
	f := newFakeKubelet(t)
	f.node("10.0.0.1")
	f.clock = f.clock.Add(nodeIdleTimeout + time.Second)
	f.node("10.0.0.2")
	if _, ok := f.nodes["10.0.0.1"]; ok || len(f.nodes) != 1 {
		t.Errorf("nodes = %v", f.nodes)
	}
}
