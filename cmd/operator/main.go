// Command operator runs the InferenceService controller.
package main

import (
	"flag"
	"os"

	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"llm-platform/api/v1alpha1"
	"llm-platform/internal/controller"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(resourcev1.AddToScheme(scheme))
}

func main() {
	var metricsAddr, probeAddr, preloaderImage, endpointPickerService string
	var endpointPickerPort int
	var leaderElect bool
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "address the metrics endpoint binds to; 0 disables it")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "address the health probe endpoint binds to; 0 disables it")
	flag.StringVar(&preloaderImage, "preloader-image", "llm-platform-preloader:dev", "image of the model-cache preloader init container")
	flag.StringVar(&endpointPickerService, "endpoint-picker-service", "llm-d-router-epp", "same-namespace llm-d Endpoint Picker Service name")
	flag.IntVar(&endpointPickerPort, "endpoint-picker-port", 9002, "llm-d Endpoint Picker gRPC Service port")
	flag.BoolVar(&leaderElect, "leader-elect", false, "enable leader election so only one replica reconciles")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	setupLog := ctrl.Log.WithName("setup")

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "llm-platform-operator.inference.llmplatform.dev",
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	if err := (&controller.InferenceServiceReconciler{
		Client:                mgr.GetClient(),
		Scheme:                mgr.GetScheme(),
		RESTMapper:            mgr.GetRESTMapper(),
		PreloaderImage:        preloaderImage,
		EndpointPickerService: endpointPickerService,
		EndpointPickerPort:    int32(endpointPickerPort),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller")
		os.Exit(1)
	}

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
