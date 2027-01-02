package main

import (
	"flag"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	metricsv "k8s.io/metrics/pkg/client/clientset/versioned"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	profilingv1alpha1 "github.com/a-kash-singh/bolometer/api/v1alpha1"
	"github.com/a-kash-singh/bolometer/internal/controller"
	"github.com/a-kash-singh/bolometer/internal/metrics"
	"github.com/a-kash-singh/bolometer/internal/notify"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(profilingv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var usageSource string
	var kubeletInsecureTLS bool

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	flag.StringVar(&usageSource, "usage-source", "metrics-server",
		"Where pod usage is read from: metrics-server, or kubelet, which shows a change sooner and needs get on nodes/metrics.")
	flag.BoolVar(&kubeletInsecureTLS, "kubelet-insecure-tls", false,
		"Do not verify the kubelets' serving certificates. Only for clusters where they are self-signed.")

	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "bolometer.bolometer.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Create Kubernetes clientset
	restConfig := mgr.GetConfig()
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create kubernetes clientset")
		os.Exit(1)
	}

	// Create metrics client
	metricsClient, err := metricsv.NewForConfig(restConfig)
	if err != nil {
		setupLog.Error(err, "unable to create metrics client")
		os.Exit(1)
	}

	// Setup reconciler
	reconciler := controller.NewProfilingConfigReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
		clientset,
		metricsClient,
		restConfig,
	)
	switch usageSource {
	case "metrics-server":
	case "kubelet":
		kubelets, err := metrics.NewKubeletCollector(restConfig, kubeletInsecureTLS)
		if err != nil {
			setupLog.Error(err, "unable to create kubelet client")
			os.Exit(1)
		}
		reconciler.UseUsageSource(kubelets)
	default:
		setupLog.Error(nil, "unknown --usage-source, use metrics-server or kubelet", "value", usageSource)
		os.Exit(1)
	}
	// From the environment and not a flag, because the URL is a secret.
	if target := os.Getenv("BOLOMETER_WEBHOOK_URL"); target != "" {
		webhook, err := notify.NewWebhook(target)
		if err != nil {
			setupLog.Error(err, "invalid BOLOMETER_WEBHOOK_URL")
			os.Exit(1)
		}
		reconciler.UseWebhook(webhook)
	}
	if err = reconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ProfilingConfig")
		os.Exit(1)
	}

	// Add health checks
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
