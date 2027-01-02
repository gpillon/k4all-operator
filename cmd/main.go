/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"crypto/tls"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/canlead"
	"github.com/gpillon/k4all-operator/internal/controller"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	"github.com/gpillon/k4all-operator/internal/version"
	// +kubebuilder:scaffold:imports
)

var (
	// The manager's scheme, the one the tests build (operatorscheme.New). A
	// new API group is added there, not in init: the tests then know it too.
	scheme   = operatorscheme.New()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	// +kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var toolsImage string
	var nodeRunnerImage string
	var tlsOpts []func(*tls.Config)

	flag.StringVar(&metricsAddr, "metrics-bind-address", "0",
		"The address the metrics endpoint binds to. Use :8443 for HTTPS or :8080 for HTTP, or 0 to disable.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "Webhook certificate directory.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "Webhook certificate file name.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "Webhook key file name.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "", "Metrics server certificate directory.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "Metrics certificate file name.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "Metrics key file name.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false, "Enable HTTP/2 for metrics and webhook servers.")
	flag.StringVar(&nodeRunnerImage, "node-runner-image", controller.DefaultNodeRunnerImage,
		"Image of the pods that run a script on a node (network tests, node firewall, API VIP, removal of Multus): "+
			"it needs only a shell and nsenter, the tools are the node's own.")
	flag.StringVar(&toolsImage, "tools-image", hooks.DefaultToolsImage,
		"Container image used for node-level operations (binary install, static pods).")

	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			c.NextProtos = []string{"http/1.1"}
		})
	}

	var metricsCertWatcher, webhookCertWatcher *certwatcher.CertWatcher

	webhookTLSOpts := tlsOpts
	if len(webhookCertPath) > 0 {
		var err error
		webhookCertWatcher, err = certwatcher.New(
			filepath.Join(webhookCertPath, webhookCertName),
			filepath.Join(webhookCertPath, webhookCertKey),
		)
		if err != nil {
			setupLog.Error(err, "failed to initialize webhook certificate watcher")
			os.Exit(1)
		}
		webhookTLSOpts = append(webhookTLSOpts, func(config *tls.Config) {
			config.GetCertificate = webhookCertWatcher.GetCertificate
		})
	}

	webhookServer := webhook.NewServer(webhook.Options{TLSOpts: webhookTLSOpts})

	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}
	if secureMetrics {
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}
	if len(metricsCertPath) > 0 {
		var err error
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(metricsCertPath, metricsCertName),
			filepath.Join(metricsCertPath, metricsCertKey),
		)
		if err != nil {
			setupLog.Error(err, "failed to initialize metrics certificate watcher")
			os.Exit(1)
		}
		metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
			config.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}

	// Every client of the API server is made from the manager's config.
	restConfig, err := egress.WithoutProxy(ctrl.GetConfigOrDie())
	if err != nil {
		setupLog.Error(err, "unable to set up the client of the API server")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:           scheme,
		NewClient:        controller.NewClient,
		Metrics:          metricsServerOptions,
		WebhookServer:    webhookServer,
		LeaderElection:   enableLeaderElection,
		LeaderElectionID: "ebd8f187.magesgate.com",
		// The operator evicts its own pod from a node it drains (k4all#97):
		// the lease goes with the stopping pod, so the next one leads at once
		// instead of after the lease expires. main returns as soon as the
		// manager stops, which this needs.
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	self := types.NamespacedName{Namespace: os.Getenv("POD_NAMESPACE"), Name: os.Getenv("POD_NAME")}
	// The pods that run a script on a node live next to the operator.
	runnerNamespace := self.Namespace
	if runnerNamespace == "" {
		runnerNamespace = "k4all-operator-system"
	}
	podLogs, err := controller.PodLogs(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to read pod logs")
		os.Exit(1)
	}
	nodeRunner := &controller.NodeRunner{
		Client:    mgr.GetClient(),
		Namespace: runnerNamespace,
		Image:     nodeRunnerImage,
		Logs:      podLogs,
	}
	if err = (&controller.ReleaseReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		RestConfig: mgr.GetConfig(),
		ToolsImage: toolsImage,
		Log:        ctrl.Log.WithName("controllers").WithName("Release"),
		APIReader:  mgr.GetAPIReader(),
		Recorder:   mgr.GetEventRecorder("k4all-operator"),
		Runner:     nodeRunner,
		Self:       self,
		Version:    version.Release(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Release")
		os.Exit(1)
	}

	if err = (&controller.NodeConfigReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Log:       ctrl.Log.WithName("controllers").WithName("NodeConfig"),
		APIReader: mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeConfig")
		os.Exit(1)
	}
	// The ClusterUpgrade and the node-settings rollout change one node at a
	// time between them.
	nodeLock := &controller.NodeLock{}
	if err := (&controller.ClusterUpgradeReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		APIReader: mgr.GetAPIReader(),
		Graphs:    &upgradegraph.Fetcher{Egress: hooks.DownloadSource(mgr.GetClient())},
		Self:      self,
		Lock:      nodeLock,
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterUpgrade")
		os.Exit(1)
	}
	if err := (&controller.MetadataReconciler{
		Client:    mgr.GetClient(),
		Reader:    mgr.GetCache(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
		Log:       ctrl.Log.WithName("controllers").WithName("Metadata"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Metadata")
		os.Exit(1)
	}
	if err := (&controller.NodeSettingsReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		APIReader: mgr.GetAPIReader(),
		Self:      self,
		Lock:      nodeLock,
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeSettings")
		os.Exit(1)
	}
	if err := (&controller.NetworkReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
		Runner:    nodeRunner,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Network")
		os.Exit(1)
	}
	if err := (&controller.NetworkTestReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
		Runner:    nodeRunner,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NetworkTest")
		os.Exit(1)
	}
	if err := (&controller.FirewallReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
		Runner:    nodeRunner,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Firewall")
		os.Exit(1)
	}
	if err := (&controller.NodeJoinReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("k4all-operator"),
		Runner:    nodeRunner,
		Lock:      nodeLock,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "NodeJoin")
		os.Exit(1)
	}
	// +kubebuilder:scaffold:builder

	if metricsCertWatcher != nil {
		if err := mgr.Add(metricsCertWatcher); err != nil {
			setupLog.Error(err, "unable to add metrics certificate watcher")
			os.Exit(1)
		}
	}
	if webhookCertWatcher != nil {
		if err := mgr.Add(webhookCertWatcher); err != nil {
			setupLog.Error(err, "unable to add webhook certificate watcher")
			os.Exit(1)
		}
	}

	ctx := ctrl.SetupSignalHandler()
	// Ready says that this operator could lead (canlead). The manager's own
	// probe endpoint would answer with the reason withheld.
	ready := &canlead.Checker{
		Reader: mgr.GetAPIReader(),
		Writer: mgr.GetClient(),
		Mapper: mgr.GetRESTMapper(),
		Scheme: mgr.GetScheme(),
		Group:  k4allv1alpha1.GroupVersion,
		Log:    ctrl.Log.WithName("ready"),
	}
	if enableLeaderElection {
		ready.LeaseNamespace = runnerNamespace
	}
	if probeAddr != "" && probeAddr != "0" {
		if err := mgr.Add(probeServer(probeAddr, ready)); err != nil {
			setupLog.Error(err, "unable to add the probe endpoint")
			os.Exit(1)
		}
	}
	go ready.Run(ctx)

	setupLog.Info("starting manager", "version", version.Version)
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// probeServer answers the kubelet's probes: /healthz says that the process
// runs, /readyz what ready says.
func probeServer(addr string, ready http.Handler) *manager.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.Handle("/readyz", ready)
	return &manager.Server{Name: "health probe", Server: &http.Server{
		Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}}
}
