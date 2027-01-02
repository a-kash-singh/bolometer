package controller

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
	"github.com/a-kash-singh/bolometer/internal/notify"
	"github.com/a-kash-singh/bolometer/internal/profiler"
)

func TestCaptureMessage(t *testing.T) {
	var goroutines bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&goroutines, 0); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 1, 2, 10, 15, 0, 0, time.UTC)
	profiles := []profiler.Profile{
		{Type: "goroutine", Data: goroutines.Bytes(), Timestamp: at},
		{Type: "heap", Data: []byte("broken"), Timestamp: at},
	}
	config := createTestProfilingConfig("cfg", "default")
	config.Spec.S3Config = profilingv1alpha1.S3Configuration{Bucket: "b", Prefix: "p"}
	pod := createTestPod("app-0", "default", true)
	pod.Labels = map[string]string{"app": "shop"}

	got := captureMessage(pod, config, profiles, "CPU <!channel>")
	for _, want := range []string{
		"Captured default/app-0: CPU &lt;!channel&gt;\ngoroutine: ",
		"%",
		"\ns3://b/p/2027-01-02/shop/20270102-101500-app-0-goroutine.pprof",
		"\nheap: no summary\ns3://b/p/2027-01-02/shop/20270102-101500-app-0-heap.pprof",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	config.Spec.GCSConfig = &profilingv1alpha1.GCSConfiguration{Bucket: "g"}
	if got := captureMessage(pod, config, profiles, "x"); !strings.Contains(got, "\ngs://g/2027-01-02/shop/") {
		t.Errorf("wrong location in:\n%s", got)
	}
}

// A failing webhook is reported, but the capture still counts and starts the
// pod's cooldown.
func TestNotification(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		received := make(chan struct{}, 2)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			received <- struct{}{}
			w.WriteHeader(status)
		}))
		defer server.Close()
		webhook, err := notify.NewWebhook(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		config := createTestProfilingConfig("cfg", "default")
		h := newValidityHarness(t, config)
		h.r.UseWebhook(webhook)
		h.r.captureFn = func(context.Context, *corev1.Pod, *profilingv1alpha1.ProfilingConfig, string) (captureResult, error) {
			return captureResult{Profiles: 1, Uploaded: 1, Message: "hello"}, nil
		}
		m := &configMonitor{slots: make(chan struct{}, 1), statsKick: make(chan struct{}, 1), changed: make(chan struct{}), config: config}
		h.r.startCapture(context.Background(), m, createTestPod("app-0", "default", true), config, "test", true, logr.Discard())
		m.captures.Wait()
		if len(received) != 1 {
			t.Errorf("status %d: %d messages received", status, len(received))
		}
		if got := m.pendingStats(); got.profiles != 1 || got.uploads != 1 {
			t.Errorf("status %d: counted %+v", status, got)
		}
		if status == http.StatusOK {
			expectEvents(t, "sent", h.events())
		} else {
			expectEvents(t, "refused", h.events(), "Warning NotificationFailed Pod default/app-0: the webhook answered with status 403")
		}
	}
}
