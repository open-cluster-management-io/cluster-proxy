package controllers

import (
	"context"
	"errors"
	"time"

	"github.com/openshift/library-go/pkg/crypto"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	informercorev1 "k8s.io/client-go/informers/core/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	predicate "sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"open-cluster-management.io/cluster-proxy/pkg/constant"
	proxyclient "open-cluster-management.io/cluster-proxy/pkg/generated/clientset/versioned/typed/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
	certrotation "open-cluster-management.io/sdk-go/pkg/certrotation"
)

var _ reconcile.Reconciler = &reconcileServerCertificates{}

var (
	// certificatesNamespace is the namespace where signer secret and generated server certificates secret is stored.
	certificatesNamespace string
	signerSecretName      string
	signerSecretNamespace string
	agentImage            string
)

func addFlagsForCertController(cmd *cobra.Command) {
	cmd.Flags().StringVar(&certificatesNamespace, "certificates-namespace", "default", "The namespace where the secret is stored.")

	cmd.Flags().StringVar(&signerSecretName, "signer-secret-name", "cluster-proxy-signer", "The name of the secret that contains the signer certificate and key.") // the default value align with the signer-secret-name in manager-deployment.yaml.
	cmd.Flags().StringVar(&signerSecretNamespace, "signer-secret-namespace", "default", "The namespace where the secret is stored.")
	cmd.Flags().StringVar(&agentImage, "agent-image", "", "The image of agent") // TODO: remove this flag after the template in the backplane-operator repo is removed.
}

// reconcileServerCertificates sign certificates for the server with the signer ca created by the cluster-proxy.
type reconcileServerCertificates struct {
	client                                  client.Client
	configs                                 proxyclient.ManagedProxyConfigurationInterface
	serverCertRotation                      *certrotation.TargetRotation
	signerSecretName, signerSecretNamespace string
}

func registerCertController(certNamespace string,
	signerSecretName, signerSecretNamespace string,
	servingSecrets informercorev1.SecretInformer,
	secretGetter corev1client.SecretsGetter,
	configs proxyclient.ManagedProxyConfigurationInterface,
	mgr manager.Manager) error {

	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Secret{}).
		WithEventFilter(predicate.NewPredicateFuncs(func(object client.Object) bool {
			return object.GetName() == signerSecretName && object.GetNamespace() == signerSecretNamespace
		})).
		// The serving certificate is reissued from the signer, so a change to the
		// serving Secret itself - including its deletion - has to reach this
		// controller too. Without it a deleted serving certificate is noticed only
		// when the Pod restarts.
		WatchesRawSource(&source.Informer{
			Informer:   servingSecrets.Informer(),
			Predicates: []predicate.Predicate{predicate.ResourceVersionChangedPredicate{}},
			Handler: handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{
					Namespace: signerSecretNamespace,
					Name:      signerSecretName,
				}}}
			}),
		}).
		Complete(afterSecretSync(servingSecrets.Informer(), &reconcileServerCertificates{
			client:                mgr.GetClient(),
			configs:               configs,
			signerSecretName:      signerSecretName,
			signerSecretNamespace: signerSecretNamespace,
			serverCertRotation: &certrotation.TargetRotation{
				Namespace: certNamespace,
				Name:      constant.ServerCertSecretName,
				Validity:  time.Hour * 24 * 180, // align with the signer ca by cluster-proxy
				HostNames: []string{"*", "localhost", "127.0.0.1", "*.open-cluster-management.proxy"},
				Lister:    servingSecrets.Lister(),
				Client:    secretGetter,
			},
		}))
}

// afterSecretSync holds a reconcile until the Secret informer has synced. The
// rotation decides whether to reissue from the informer's cache, so reconciling
// against a cache that has not caught up can read a Secret that is already gone
// and skip reissuing it.
func afterSecretSync(informer cache.SharedIndexInformer, reconciler reconcile.Reconciler) reconcile.Reconciler {
	return reconcile.Func(func(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
		if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
			return reconcile.Result{}, errors.New("timed out waiting for the secret cache to sync")
		}
		return reconciler.Reconcile(ctx, request)
	})
}

func (r *reconcileServerCertificates) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	// get signer secret
	signerSecret := &corev1.Secret{}
	err := r.client.Get(ctx, types.NamespacedName{
		Name:      r.signerSecretName,
		Namespace: r.signerSecretNamespace,
	}, signerSecret)
	if err != nil {
		return reconcile.Result{}, err
	}

	ca, err := crypto.GetCAFromBytes(signerSecret.Data[selfsigned.TLSCACert], signerSecret.Data[selfsigned.TLSCAKey])
	if err != nil {
		return reconcile.Result{}, err
	}

	// The configuration may have been deleted and created again since this process
	// started, which gives it a new UID. An owner reference captured at start-up
	// would name a configuration that no longer exists, and the certificate written
	// with it is collected as soon as it is created.
	config, err := r.configs.Get(ctx, constant.AddonName, metav1.GetOptions{})
	if err != nil {
		return reconcile.Result{}, err
	}
	if !config.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}
	rotation := *r.serverCertRotation
	rotation.OwnerReference = selfsigned.NewOwnerReferenceFromConfig(config)
	if err := refreshServingCertificateOwner(ctx, &rotation); err != nil {
		return reconcile.Result{}, err
	}

	if err := rotation.EnsureTargetCertKeyPair(ca, ca.Config.Certs); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

// Rotation skips valid certificates and preserves existing owner references
// on renewal. Replace only the UID left by this controller before a rebuild.
func refreshServingCertificateOwner(ctx context.Context, rotation *certrotation.TargetRotation) error {
	secret, err := rotation.Lister.Secrets(rotation.Namespace).Get(rotation.Name)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if secret.Type != corev1.SecretTypeTLS || len(secret.OwnerReferences) != 1 || !secret.DeletionTimestamp.IsZero() {
		return nil
	}
	current, owner := secret.OwnerReferences[0], rotation.OwnerReference
	if current.APIVersion != owner.APIVersion || current.Kind != owner.Kind || current.Name != owner.Name ||
		current.Controller != nil || current.UID == owner.UID {
		return nil
	}
	updated := secret.DeepCopy()
	updated.OwnerReferences[0].UID = owner.UID
	_, err = rotation.Client.Secrets(rotation.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
	return err
}
