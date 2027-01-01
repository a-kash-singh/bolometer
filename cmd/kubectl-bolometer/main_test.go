package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
	"github.com/a-kash-singh/bolometer/internal/controller"
	"github.com/a-kash-singh/bolometer/internal/metrics"
)

// Flags work before and after the name, as with kubectl.
func TestParseArgs(t *testing.T) {
	for _, args := range [][]string{{"pod", "-n", "shop"}, {"-n", "shop", "pod"}} {
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		ns := fs.String("n", "", "")
		names, err := parseArgs(fs, args)
		if err != nil || *ns != "shop" || !reflect.DeepEqual(names, []string{"pod"}) {
			t.Errorf("%v: names %v, namespace %q, err %v", args, names, *ns, err)
		}
	}
}

// Unknown types are refused before anything is captured.
func TestParseTypes(t *testing.T) {
	if got, err := parseTypes("heap, cpu"); err != nil || !reflect.DeepEqual(got, []string{"heap", "cpu"}) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", "heap,", "memory", "../x"} {
		if _, err := parseTypes(bad); err == nil {
			t.Errorf("parseTypes(%q) succeeded", bad)
		}
	}
}

// doctor reports each kind of problem with a failing exit, and none when all is well.
func TestDoctor(t *testing.T) {
	requests := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}
	tests := []struct {
		name     string
		annotate bool
		requests corev1.ResourceList
		ready    bool
		probeErr error
		usageErr error
		want     string
		fails    bool
	}{
		{"healthy", true, requests, true, nil, nil, "cpu 42% (triggers above 80%)", false},
		{"not annotated", false, requests, true, nil, nil, "lack the annotation", true},
		{"no requests", true, nil, true, nil, nil, "no cpu or memory request", false},
		{"pprof down", true, requests, true, errors.New("refused"), nil, "pprof is not reachable: refused", true},
		{"no metrics", true, requests, true, nil, errors.New("not found"), "no usage metrics: not found", true},
		{"operator down", true, requests, false, nil, nil, "has not processed this config", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-0", Namespace: "shop"},
				Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{Requests: tt.requests}}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			if tt.annotate {
				pod.Annotations = map[string]string{controller.ProfilingEnabledAnnotation: "true"}
			}
			config := &profilingv1alpha1.ProfilingConfig{ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "shop"}}
			config.Spec.Thresholds.CPUThresholdPercent = 80
			if tt.ready {
				config.Status.Conditions = []metav1.Condition{{Type: controller.ConditionReady, Status: metav1.ConditionTrue}}
			}
			scheme := runtime.NewScheme()
			if err := profilingv1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			d := &doctor{out: &out,
				client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build(),
				pods:   controller.NewPodWatcher(k8sfake.NewSimpleClientset(pod)),
				probe:  func(context.Context, *corev1.Pod) error { return tt.probeErr },
				usage: func(context.Context, string, string, *corev1.Pod) (*metrics.PodMetrics, error) {
					return &metrics.PodMetrics{CPUUsagePercent: 42}, tt.usageErr
				}}
			err := d.run(context.Background(), "shop", "")
			if errors.Is(err, errProblems) != tt.fails || (err != nil && !tt.fails) {
				t.Errorf("err = %v, want problems: %v", err, tt.fails)
			}
			if !strings.Contains(out.String(), tt.want) {
				t.Errorf("output lacks %q:\n%s", tt.want, out.String())
			}
		})
	}
}
