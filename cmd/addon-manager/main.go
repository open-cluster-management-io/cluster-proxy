/*
Copyright 2021.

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
	"context"
	"flag"
	"os"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.

	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	cliflag "k8s.io/component-base/cli/flag"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"

	cpv1alpha2 "sigs.k8s.io/cluster-inventory-api/apis/v1alpha2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"open-cluster-management.io/addon-framework/pkg/addonmanager"
	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	addonclient "open-cluster-management.io/api/client/addon/clientset/versioned"
	clusterv1beta2 "open-cluster-management.io/api/cluster/v1beta2"
	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/config"
	"open-cluster-management.io/cluster-proxy/pkg/features"
	proxyclient "open-cluster-management.io/cluster-proxy/pkg/generated/clientset/versioned"
	"open-cluster-management.io/cluster-proxy/pkg/proxyagent/agent"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/controllers"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
	"open-cluster-management.io/cluster-proxy/pkg/utils"
	sdktls "open-cluster-management.io/sdk-go/pkg/tls"
	//+kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(addonv1beta1.Install(scheme))
	utilruntime.Must(proxyv1alpha1.AddToScheme(scheme))
	utilruntime.Must(clusterv1beta2.Install(scheme))
	utilruntime.Must(cpv1alpha2.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var signerSecretNamespace, signerSecretName string
	var enableKubeAPIProxy bool
	var enableServiceProxy bool
	var enableNetworkPolicies bool
	var imagePullPolicy string
	var featureGates map[string]bool

	logger := textlogger.NewLogger(textlogger.NewConfig())
	klog.SetOutput(os.Stdout)
	klog.InitFlags(flag.CommandLine)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":58080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":58081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&signerSecretNamespace, "signer-secret-namespace", "default",
		"The namespace of the secret to store the signer CA")
	flag.StringVar(&signerSecretName, "signer-secret-name", "cluster-proxy-signer",
		"The name of the secret to store the signer CA")
	flag.StringVar(&config.AgentImageName, "agent-image-name",
		config.AgentImageName,
		"The name of the addon agent's image")
	flag.BoolVar(&enableKubeAPIProxy, "enable-kube-api-proxy", true, "Enable proxy to agent kube-apiserver")
	flag.BoolVar(&enableServiceProxy, "enable-service-proxy", true, "Enable service proxy")
	flag.BoolVar(&enableNetworkPolicies, "enable-network-policies", false,
		"Enable NetworkPolicies for the managed-cluster proxy-agent")
	flag.StringVar(&config.DefaultAddonInstallNamespace, "agent-install-namespace", config.DefaultAddonInstallNamespace,
		"The default namespace to install the addon agents.")
	flag.StringVar(&imagePullPolicy, "image-pull-policy", string(corev1.PullIfNotPresent), "The image pull policy for the addon manager")
	flag.Var(cliflag.NewMapStringBool(&featureGates), "feature-gates",
		"A set of key=value pairs that describe feature gates for alpha/experimental features. "+
			"Options are:\n"+strings.Join(features.FeatureGates.KnownFeatures(), "\n"))

	flag.Parse()

	// Apply feature gates
	if err := features.FeatureGates.SetFromMap(featureGates); err != nil {
		setupLog.Error(err, "failed to set feature gates")
		os.Exit(1)
	}

	// pipe controller-runtime logs to klog
	ctrl.SetLogger(logger)

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "cluster-proxy-addon-manager",
	})
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	nativeClient, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to set up kubernetes native client")
		os.Exit(1)
	}

	addonClient, err := addonclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to set up ocm addon client")
		os.Exit(1)
	}

	nativeInformer := informers.NewSharedInformerFactoryWithOptions(nativeClient, 0)

	// loading ManagedProxyConfiguration for owner reference
	proxyClient, err := proxyclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to set up proxy client")
		os.Exit(1)
	}
	proxyConfig, err := proxyClient.ProxyV1alpha1().ManagedProxyConfigurations().Get(
		context.TODO(), "cluster-proxy", metav1.GetOptions{})
	if err != nil {
		setupLog.Error(err, "failed to get ManagedProxyConfiguration 'cluster-proxy'")
		os.Exit(1)
	}
	ownerRef := selfsigned.NewOwnerReferenceFromConfig(proxyConfig)

	// loading self-signer
	selfSigner, err := selfsigned.NewSelfSignerFromSecretOrGenerate(
		nativeClient, signerSecretNamespace, signerSecretName, ownerRef)
	if err != nil {
		setupLog.Error(err, "failed loading self-signer")
		os.Exit(1)
	}

	ctx, cancel := context.WithCancel(ctrl.SetupSignalHandler())
	defer cancel()

	podNamespace := os.Getenv("POD_NAMESPACE")
	if len(podNamespace) == 0 {
		klog.Fatalf("Pod namespace is empty, please set the ENV for POD_NAMESPACE")
	}

	// Using common code to watch for the TLS Profile configmap and restart.
	// Note that technically this addon-manager does not serve any thing with tls directly and only
	// updates the configuration in the proxyServer via the RegisterClusterManagementAddonReconciler.
	// So we could alternatively add a watch there on the configmap and simply reconcile.
	// This way keeps it simpler with common code, but does restart when the configmap changes
	sdkTLSConfig, err := sdktls.StartTLSConfigMapWatcher(ctx, nativeClient, podNamespace, func() {
		klog.Info("TLS ConfigMap changed, shutting down gracefully for restart")
		cancel()
	})
	if err != nil {
		setupLog.Error(err, "failed to start TLS ConfigMap watcher")
		os.Exit(1)
	}
	klog.Infof("TLS config loaded: minVersion=%s, ciphersuites=%s, groups=%s", sdktls.VersionToString(sdkTLSConfig.MinVersion),
		sdktls.CipherSuitesToString(sdkTLSConfig.CipherSuites), sdktls.GroupsToString(sdkTLSConfig.Groups))

	if err := controllers.RegisterClusterManagementAddonReconciler(
		mgr,
		selfSigner,
		nativeClient,
		nativeInformer.Core().V1().Secrets(),
		imagePullPolicy,
		ownerRef,
		sdkTLSConfig,
	); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ClusterManagementAddonReconciler")
		os.Exit(1)
	}

	readiness := &utils.ControllerReadiness{
		Cache:         mgr.GetCache(),
		Watched:       []client.Object{&proxyv1alpha1.ManagedProxyConfiguration{}},
		SecretsSynced: nativeInformer.Core().V1().Secrets().Informer().HasSynced,
	}
	if features.FeatureGates.Enabled(features.ClusterProfile) {
		readiness.Watched = append(readiness.Watched, &cpv1alpha2.ClusterProfile{})
		setupLog.Info("ClusterProfile feature gate is enabled")
		if err := controllers.SetupClusterProfileReconciler(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ClusterProfileReconciler")
			os.Exit(1)
		}
	}

	//+kubebuilder:scaffold:builder
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.Add(readiness); err != nil {
		setupLog.Error(err, "unable to register controller cache sync")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("caches", readiness.Check(ctx)); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	addonManager, err := addonmanager.New(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	clusterProxyAddon, err := agent.NewAgentAddon(
		selfSigner,
		signerSecretNamespace,
		mgr.GetClient(),
		nativeClient,
		enableKubeAPIProxy,
		enableServiceProxy,
		enableNetworkPolicies,
		addonClient,
	)
	if err != nil {
		setupLog.Error(err, "unable to instantiate cluster-proxy addon")
		os.Exit(1)
	}

	if err := addonManager.AddAgent(clusterProxyAddon); err != nil {
		setupLog.Error(err, "unable to register cluster-proxy addon")
		os.Exit(1)
	}

	go nativeInformer.Start(ctx.Done())
	go func() {
		<-mgr.Elected()
		if err := addonManager.Start(ctx); err != nil {
			setupLog.Error(err, "unable to start addon manager")
			os.Exit(1)
		}
	}()
	setupLog.Info("starting manager")
	if err := mgr.Start(ctx); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}
