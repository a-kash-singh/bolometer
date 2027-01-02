package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime/pprof"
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

// Mistakes end in an error that says what is wrong, before anything is
// captured or written.
func TestRun_Mistakes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The namespace comes from the kubeconfig context.
		if r.URL.Path != "/api/v1/namespaces/shop/pods/pending" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonNotFound, Code: http.StatusNotFound, Message: "pod not found"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(corev1.Pod{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "shop"}, Status: corev1.PodStatus{Phase: corev1.PodPending}})
	}))
	defer srv.Close()
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "config")
	if err := os.WriteFile(kubeconfig, []byte(fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"c",
"clusters":[{"name":"c","cluster":{"server":%q}}],"users":[{"name":"u","user":{}}],
"contexts":[{"name":"c","context":{"cluster":"c","user":"u","namespace":"shop"}}]}`, srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "out")
	for _, tt := range []struct {
		args string
		want string
	}{
		{"profile", `unknown command "profile"`},
		{"capture", "expected one name, got 0"},
		{"capture a b", "expected one name, got 2"},
		{"capture pending --types memory", `unknown profile type "memory"`},
		{"capture pending --port 70000", "not a valid port"},
		{"capture pending", "pod pending is Pending, not Running"},
		{"capture gone", "pod not found"},
		{"capture pending --context other", "context was not found for specified context: other"},
	} {
		args := strings.Fields(tt.args)
		if args[0] == "capture" {
			args = append(args, "--kubeconfig", kubeconfig, "-o", output)
		}
		var out bytes.Buffer
		err := run(context.Background(), args, &out)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.args, err, tt.want)
		}
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Errorf("the output directory was created: %v", err)
	}
}

// diff needs no cluster, and refuses what it cannot compare.
func TestDiff(t *testing.T) {
	dir := t.TempDir()
	write := func(name, kind string) string {
		var b bytes.Buffer
		if err := pprof.Lookup(kind).WriteTo(&b, 0); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	heap, goroutines := write("heap", "heap"), write("goroutines", "goroutine")
	var out bytes.Buffer
	if err := run(context.Background(), []string{"diff", heap, heap}, &out); err != nil || !strings.Contains(out.String(), "(total)") {
		t.Errorf("err %v, output:\n%s", err, out.String())
	}
	for _, args := range [][]string{{"diff"}, {"diff", heap}, {"diff", heap, goroutines}, {"diff", heap, filepath.Join(dir, "missing")}, {"diff", "-n", heap}} {
		if err := run(context.Background(), args, &out); err == nil {
			t.Errorf("%v succeeded", args)
		}
	}
}
