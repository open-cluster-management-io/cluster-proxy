package controllers

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"k8s.io/klog/v2/textlogger"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"open-cluster-management.io/cluster-proxy/pkg/constant"

	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	proxyclient "open-cluster-management.io/cluster-proxy/pkg/generated/clientset/versioned"
)

func init() {
	logger := textlogger.NewLogger(textlogger.NewConfig())
	log.SetLogger(logger)

	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
}

var (
	scheme = runtime.NewScheme()

	metricsAddr, probeAddr string
	enableLeaderElection   bool
)

func NewControllersCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "controllers",
		Short: "controllers",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runControllerManager(cmd.Context())
		},
	}

	addFlags(cmd)
	addFlagsForCertController(cmd)

	return cmd
}

func addFlags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&metricsAddr, "metrics-addr", ":8080", "The address the metric endpoint binds to.")
	cmd.Flags().StringVar(&probeAddr, "health-probe-addr", ":8081", "The address the probe endpoint binds to.")
	cmd.Flags().BoolVar(&enableLeaderElection, "enable-leader-election", false,
		"Enable leader election for controller manager. Enabling this will ensure there is only one active controller manager.")
}

func runControllerManager(ctx context.Context) error {
	// Setup clients, informers and listers.
	kubeConfig, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("get Kubernetes config: %w", err)
	}

	// secret client and lister
	nativeClient, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}
	// Watch only the serving certificate, so the cache this controller reconciles
	// against stays small and its sync is quick.
	informerFactory := informers.NewSharedInformerFactoryWithOptions(nativeClient, 10*time.Minute,
		informers.WithNamespace(certificatesNamespace),
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector("metadata.name", constant.ServerCertSecretName).String()
		}))
	servingSecrets := informerFactory.Core().V1().Secrets()
	// Instantiate the shared informer before starting the factory; one created
	// afterwards is never started and its cache never syncs.
	servingSecrets.Informer()

	go informerFactory.Start(ctx.Done())

	// New controller manager
	mgr, err := manager.New(kubeConfig, manager.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		WebhookServer: webhook.NewServer(webhook.Options{
			Port: 9443,
		}),
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "cluster-proxy-service-proxy",
	})
	if err != nil {
		klog.Error(err, "unable to set up overall controller manager")
		return fmt.Errorf("set up controller manager: %w", err)
	}

	// The certificate owner is read per reconcile, so that a configuration deleted
	// and created again under the same name is followed.
	proxyClient, err := proxyclient.NewForConfig(mgr.GetConfig())
	if err != nil {
		return fmt.Errorf("set up proxy client: %w", err)
	}
	// Register CertController
	err = registerCertController(certificatesNamespace, signerSecretName, signerSecretNamespace,
		servingSecrets, nativeClient.CoreV1(), proxyClient.ProxyV1alpha1().ManagedProxyConfigurations(), mgr)
	if err != nil {
		klog.Error(err, "unable to set up cert-controller")
		return fmt.Errorf("set up cert controller: %w", err)
	}

	if err := mgr.Start(ctx); err != nil {
		klog.Error(err, "problem running manager")
		return fmt.Errorf("run controller manager: %w", err)
	}
	return nil
}
