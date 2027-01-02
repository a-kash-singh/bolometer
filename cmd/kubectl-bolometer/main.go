// kubectl-bolometer is a kubectl plugin: "kubectl bolometer capture" saves
// profiles of a pod to local files, "kubectl bolometer diff" compares two of
// them, and "kubectl bolometer doctor" explains why a ProfilingConfig is not
// capturing anything.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metricsv "k8s.io/metrics/pkg/client/clientset/versioned"
	"sigs.k8s.io/controller-runtime/pkg/client"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
	"github.com/a-kash-singh/bolometer/internal/controller"
	"github.com/a-kash-singh/bolometer/internal/hotspots"
	"github.com/a-kash-singh/bolometer/internal/metrics"
	"github.com/a-kash-singh/bolometer/internal/profiler"
)

const usage = `Usage:
  kubectl bolometer capture POD [-n NAMESPACE] [--types heap,cpu] [--port 6060] [-o DIR]
      Capture profiles from one pod now and save them locally.
      Needs neither the operator nor S3. A cpu profile takes 30 seconds.

  kubectl bolometer diff BEFORE AFTER
      Show which functions grew or shrank between two profile files.

  kubectl bolometer doctor [CONFIG] [-n NAMESPACE]
      Check every step a ProfilingConfig depends on and say what to fix.

capture and doctor accept --context and --kubeconfig.
`

// errProblems makes doctor exit 1 without printing another error line.
var errProblems = errors.New("problems found")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout)
	switch {
	case err == nil || errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errProblems):
		os.Exit(1)
	default:
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

type options struct {
	namespace, context, kubeconfig string
	types, dir                     string
	port                           int
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usage)
		return nil
	}
	command := args[0]
	if command == "diff" {
		if len(args) != 3 || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[2], "-") {
			return fmt.Errorf("diff: expected two profile files\n\n%s", usage)
		}
		return diff(args[1], args[2], out)
	}
	if command != "capture" && command != "doctor" {
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}

	var o options
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(fs.Output(), usage) }
	fs.StringVar(&o.namespace, "n", "", "namespace")
	fs.StringVar(&o.namespace, "namespace", "", "namespace")
	fs.StringVar(&o.context, "context", "", "kubeconfig context")
	fs.StringVar(&o.kubeconfig, "kubeconfig", "", "path to the kubeconfig file")
	if command == "capture" {
		fs.StringVar(&o.types, "types", "heap,cpu,goroutine", "comma-separated profile types")
		fs.StringVar(&o.dir, "o", ".", "output directory")
		fs.IntVar(&o.port, "port", 0, "pprof port (default: the pod's bolometer.io/port annotation, or 6060)")
	}
	names, err := parseArgs(fs, args[1:])
	if err != nil {
		return err
	}
	if len(names) > 1 || (command == "capture" && len(names) == 0) {
		return fmt.Errorf("%s: expected one name, got %d\n\n%s", command, len(names), usage)
	}

	restConfig, err := o.connect()
	if err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	prof := profiler.NewProfiler(clientset, restConfig)
	if command == "capture" {
		return capture(ctx, clientset, prof, o, names[0], out)
	}

	scheme := runtime.NewScheme()
	if err := profilingv1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	crs, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	metricsClient, err := metricsv.NewForConfig(restConfig)
	if err != nil {
		return err
	}
	name := ""
	if len(names) == 1 {
		name = names[0]
	}
	d := &doctor{out: out, client: crs, pods: controller.NewPodWatcher(clientset),
		usage: metrics.NewCollector(metricsClient).GetPodMetrics,
		probe: func(ctx context.Context, pod *corev1.Pod) error {
			_, err := prof.CaptureProfiles(ctx, pod, []string{"goroutine"})
			return err
		}}
	return d.run(ctx, o.namespace, name)
}

// parseArgs allows flags after the name ("capture my-pod -n shop"), which
// the flag package alone does not.
func parseArgs(fs *flag.FlagSet, args []string) (names []string, err error) {
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return names, nil
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// connect loads the kubeconfig the way kubectl does and fills in the
// context's namespace when none was given.
func (o *options) connect() (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = o.kubeconfig
	cfg := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: o.context})
	if o.namespace == "" {
		ns, _, err := cfg.Namespace()
		if err != nil {
			return nil, err
		}
		o.namespace = ns
	}
	return cfg.ClientConfig()
}

func capture(ctx context.Context, clientset kubernetes.Interface, prof *profiler.Profiler, o options, name string, out io.Writer) error {
	types, err := parseTypes(o.types)
	if err != nil {
		return err
	}
	if o.port < 0 || o.port > 65535 {
		return fmt.Errorf("--port %d is not a valid port", o.port)
	}
	pod, err := clientset.CoreV1().Pods(o.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if pod.Status.Phase != corev1.PodRunning {
		return fmt.Errorf("pod %s is %s, not Running", name, pod.Status.Phase)
	}
	if o.port != 0 {
		// Only on this local copy; the pod in the cluster is not changed.
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[profiler.PprofPortAnnotation] = strconv.Itoa(o.port)
	}
	if err := os.MkdirAll(o.dir, 0o755); err != nil {
		return err
	}

	fmt.Fprintf(out, "Capturing %s from %s/%s...\n", strings.Join(types, ", "), o.namespace, name)
	profiles, captureErr := prof.CaptureProfiles(ctx, pod, types)
	var last string
	for _, p := range profiles {
		// Same file name as in S3.
		path := filepath.Join(o.dir, fmt.Sprintf("%s-%s-%s.pprof", p.Timestamp.Format("20060102-150405"), name, p.Type))
		if err := os.WriteFile(path, p.Data, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "  saved %s (%d bytes)\n", path, len(p.Data))
		if h, err := hotspots.Parse(p.Data, maxProfileBytes); err == nil {
			if top := h.Top(3); len(top) > 0 {
				fmt.Fprintf(out, "    top %s: %s\n", h.Kind, strings.Join(top, ", "))
			}
		}
		last = path
	}
	if last != "" {
		fmt.Fprintf(out, "\nOpen one with:\n  go tool pprof -http=:8081 %s\n", last)
	}
	if captureErr != nil {
		return fmt.Errorf("%w\n\nIs net/http/pprof served in the pod, on the port given by --port or the %s annotation (default %d)?",
			captureErr, profiler.PprofPortAnnotation, profiler.DefaultPprofPort)
	}
	return nil
}

// maxProfileBytes limits the uncompressed size of a profile.
const maxProfileBytes = 1 << 30

// diff compares two profile files of the same type.
func diff(before, after string, out io.Writer) error {
	var parsed [2]*hotspots.Hotspots
	for i, path := range []string{before, after} {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if parsed[i], err = hotspots.Parse(data, maxProfileBytes); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return hotspots.Diff(out, parsed[0], parsed[1], 15)
}

// knownTypes are the profiles net/http/pprof serves that bolometer captures.
var knownTypes = []string{"heap", "allocs", "cpu", "goroutine", "mutex", "block", "threadcreate"}

func parseTypes(s string) ([]string, error) {
	var types []string
	for _, t := range strings.Split(s, ",") {
		t = strings.TrimSpace(t)
		known := false
		for _, k := range knownTypes {
			known = known || t == k
		}
		if !known {
			return nil, fmt.Errorf("unknown profile type %q; use %s", t, strings.Join(knownTypes, ", "))
		}
		types = append(types, t)
	}
	return types, nil
}

// doctor checks ProfilingConfigs. usage and probe are functions so that
// tests can replace the cluster.
type doctor struct {
	out    io.Writer
	client client.Client
	pods   *controller.PodWatcher
	usage  func(ctx context.Context, namespace, name string, pod *corev1.Pod) (*metrics.PodMetrics, error)
	probe  func(ctx context.Context, pod *corev1.Pod) error

	failed bool
}

func (d *doctor) ok(format string, a ...any)   { fmt.Fprintf(d.out, "  [ok]   "+format+"\n", a...) }
func (d *doctor) warn(format string, a ...any) { fmt.Fprintf(d.out, "  [warn] "+format+"\n", a...) }
func (d *doctor) fail(format string, a ...any) {
	d.failed = true
	fmt.Fprintf(d.out, "  [FAIL] "+format+"\n", a...)
}
func (d *doctor) fix(format string, a ...any) { fmt.Fprintf(d.out, "         fix: "+format+"\n", a...) }

func (d *doctor) run(ctx context.Context, namespace, name string) error {
	var configs []profilingv1alpha1.ProfilingConfig
	var err error
	if name != "" {
		config := profilingv1alpha1.ProfilingConfig{}
		err = d.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &config)
		configs = append(configs, config)
	} else {
		list := profilingv1alpha1.ProfilingConfigList{}
		err = d.client.List(ctx, &list, client.InNamespace(namespace))
		configs = list.Items
	}
	if meta.IsNoMatchError(err) {
		return errors.New("the ProfilingConfig CRD is not installed; install the chart first (see the README)")
	}
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("no ProfilingConfig %q in namespace %q", name, namespace)
	}
	if err != nil {
		return err
	}
	if len(configs) == 0 {
		return fmt.Errorf("no ProfilingConfig in namespace %q", namespace)
	}
	for i := range configs {
		if err := d.checkConfig(ctx, &configs[i]); err != nil {
			return err
		}
	}
	if d.failed {
		return errProblems
	}
	return nil
}

func (d *doctor) checkConfig(ctx context.Context, config *profilingv1alpha1.ProfilingConfig) error {
	fmt.Fprintf(d.out, "ProfilingConfig %s/%s\n", config.Namespace, config.Name)

	ready := meta.FindStatusCondition(config.Status.Conditions, controller.ConditionReady)
	switch {
	case ready == nil || ready.ObservedGeneration < config.Generation:
		d.fail("the operator has not processed this config")
		d.fix("check that it runs: kubectl get pods -A -l app=bolometer")
	case ready.Status != metav1.ConditionTrue:
		d.fail("%s", ready.Message)
	default:
		d.ok("the operator accepted the config")
	}

	selection, err := d.pods.SelectPods(ctx, config)
	if err != nil {
		return err
	}
	if len(selection.Matching) == 0 {
		d.fail("%s", selection.Summary())
	} else {
		d.ok("%d pod(s) selected in namespace %q", len(selection.Matching), selection.Namespace)
	}
	if n := len(selection.NotEnabled); n > 0 {
		if len(selection.Matching) > 0 {
			d.warn("%d more running pod(s) match the labels but are not annotated, for example %s", n, selection.NotEnabled[0].Name)
		}
		d.fix("add %s: \"true\" to the annotations of the workload's pod template", controller.ProfilingEnabledAnnotation)
	}
	for _, pod := range selection.Matching {
		d.checkPod(ctx, config, pod)
	}

	if config.Status.TotalProfiles > config.Status.TotalUploads {
		d.warn("%d of %d captured profiles were not uploaded", config.Status.TotalProfiles-config.Status.TotalUploads, config.Status.TotalProfiles)
		d.fix("see the events: kubectl describe profilingconfig %s -n %s", config.Name, config.Namespace)
	}
	return nil
}

func (d *doctor) checkPod(ctx context.Context, config *profilingv1alpha1.ProfilingConfig, pod *corev1.Pod) {
	if err := d.probe(ctx, pod); err != nil {
		d.fail("%s: pprof is not reachable: %v", pod.Name, err)
		d.fix("import net/http/pprof and serve it, and set the %s annotation if the port is not %d",
			profiler.PprofPortAnnotation, profiler.DefaultPprofPort)
	} else {
		d.ok("%s: pprof is reachable", pod.Name)
	}

	missing := metrics.MissingRequests(pod)
	if len(missing) > 0 {
		d.warn("%s: no %s request, so that threshold never triggers", pod.Name, strings.Join(missing, " or "))
		d.fix("set resources.requests on the container")
	}
	if len(missing) == 2 {
		return
	}
	usage, err := d.usage(ctx, pod.Namespace, pod.Name, pod)
	if err != nil {
		d.fail("%s: no usage metrics: %v", pod.Name, err)
		d.fix("check metrics-server: kubectl top pod %s -n %s (not needed if the operator runs with usageSource=kubelet)", pod.Name, pod.Namespace)
		return
	}
	t := config.Spec.Thresholds
	d.ok("%s: cpu %.0f%% (triggers above %d%%), memory %.0f%% (triggers above %d%%) of requests",
		pod.Name, usage.CPUUsagePercent, t.CPUThresholdPercent, usage.MemoryUsagePercent, t.MemoryThresholdPercent)
}
