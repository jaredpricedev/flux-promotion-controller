package main

import (
	"flag"
	"os"
	"time"

	helm "github.com/fluxcd/helm-controller/api/v2"
	kust "github.com/fluxcd/kustomize-controller/api/v1"
	source "github.com/fluxcd/source-controller/api/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/clientcmd"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"

	promotionv1alpha1 "github.com/jaredpricedev/flux-promotion-controller/api/v1alpha1"
	"github.com/jaredpricedev/flux-promotion-controller/internal/controller"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(promotionv1alpha1.AddToScheme(scheme))
	utilruntime.Must(source.AddToScheme(scheme))
	utilruntime.Must(kust.AddToScheme(scheme))
	utilruntime.Must(helm.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func main() {
	namespace := flag.String("namespace", "flux-system", "Namespace containing the policies and Flux sources")
	kubeconfig := flag.String("source-kubeconfig", "", "Trusted read-only backup kubeconfig file (default: local cluster)")
	flag.Parse()
	ctrl.SetLogger(zap.New())
	cfg := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		LeaderElection:          true,
		LeaderElectionID:        "flux-promotion-controller.promotion.jaredpricedev.io",
		LeaderElectionNamespace: *namespace,
		Cache:                   cache.Options{DefaultNamespaces: map[string]cache.Config{*namespace: {}}},
		Metrics:                 server.Options{BindAddress: "0"},
		HealthProbeBindAddress:  ":9091",
	})
	must(err)
	cfg.Timeout = 15 * time.Second
	local, err := client.New(cfg, client.Options{Scheme: scheme})
	must(err)
	var backup client.Reader = local
	if *kubeconfig != "" {
		remote, err := clientcmd.BuildConfigFromFlags("", *kubeconfig)
		must(err)
		remote.Timeout = 15 * time.Second
		backup, err = client.New(remote, client.Options{Scheme: scheme})
		must(err)
	}
	r := &controller.PromotionPolicyReconciler{Local: local, Backup: backup, Events: mgr.GetEventRecorder("flux-promotion-controller"), Now: time.Now}
	must(r.SetupWithManager(mgr))
	// +kubebuilder:scaffold:builder
	must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	must(mgr.AddReadyzCheck("readyz", healthz.Ping))
	must(mgr.Start(ctrl.SetupSignalHandler()))
}

func must(err error) {
	if err != nil {
		setupLog.Error(err, "controller failed")
		os.Exit(1)
	}
}
