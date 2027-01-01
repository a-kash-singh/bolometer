package controller

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
)

// The Ready message explains why nothing is monitored, and follows the pods.
func TestReady_SaysWhatIsMonitored(t *testing.T) {
	h := newValidityHarness(t, createTestProfilingConfig("cfg", "default"))
	pods := h.r.Clientset.CoreV1().Pods("default")
	ctx := context.Background()
	expect := func(reason, message string) {
		t.Helper()
		h.reconcile()
		c := h.ready()
		if c == nil || c.Reason != reason || !strings.Contains(c.Message, message) {
			t.Fatalf("Ready = %+v, want reason %s and a message containing %q", c, reason, message)
		}
	}

	expect(ReasonNoMatchingPods, "no pods in namespace \"default\" match")

	pod := createTestPod("app-0", "default", false)
	pod, err := pods.Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expect(ReasonNoMatchingPods, "lack the annotation bolometer.io/enabled")

	pod.Annotations = map[string]string{ProfilingEnabledAnnotation: "true"}
	pod.Status.Phase = corev1.PodPending
	if pod, err = pods.Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(ReasonNoMatchingPods, "are not running")

	pod.Status.Phase = corev1.PodRunning
	pod.Spec.Containers = []corev1.Container{{Name: "app"}}
	if pod, err = pods.Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(ReasonMonitoring, "1 of them set no CPU or memory request")

	pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}
	if _, err = pods.Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(ReasonMonitoring, "Monitoring 1 pod(s)")
	if m := h.ready().Message; strings.Contains(m, "request") {
		t.Fatalf("message still mentions requests: %q", m)
	}
}

// A failed capture is reported as an event on the config, but not when the
// failure is only the monitor being stopped.
func TestCaptureFailure_EmitsEvent(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		config := createTestProfilingConfig("cfg", "default")
		h := newValidityHarness(t, config)
		h.r.captureFn = func(context.Context, *corev1.Pod, *profilingv1alpha1.ProfilingConfig, string) (captureResult, error) {
			return captureResult{}, errors.New("connection refused")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if stopped {
			cancel()
		}
		m := &configMonitor{slots: make(chan struct{}, 1), statsKick: make(chan struct{}, 1), changed: make(chan struct{}), config: config}
		if got := h.r.startCapture(ctx, m, createTestPod("app-0", "default", true), config, "test", true, logr.Discard()); got != captureStarted {
			t.Fatalf("startCapture = %v", got)
		}
		done := make(chan struct{})
		go func() { m.captures.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("capture did not finish")
		}
		if stopped {
			expectEvents(t, "stopped", h.events())
		} else {
			expectEvents(t, "failed", h.events(), "Warning CaptureFailed Pod default/app-0: connection refused")
		}
	}
}

// Reconcile patches status.activePods and status.conditions alone. The API
// server (unlike the fake client) rejects that if the CRD requires any other
// status field, and then no new config ever shows a status.
func TestCRD_StatusHasNoRequiredFields(t *testing.T) {
	for _, path := range []string{"../../config/crd/bolometer.io_profilingconfigs.yaml", "../../helm/bolometer/templates/crd.yaml"} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, status, found := strings.Cut(string(data), "\n          status:\n")
		if !found {
			t.Fatalf("%s: no status schema", path)
		}
		if strings.Contains(status, "\n            required:") {
			t.Errorf("%s: the status schema has required fields", path)
		}
	}
}
