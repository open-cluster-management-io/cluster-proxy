package controllers

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
)

func TestEnsureSignerSecretRestoresDeletedSigner(t *testing.T) {
	ctx := context.Background()
	primary, east := newCertificateConfig(common.AddonName), newCertificateConfig("east")
	primary.UID = "recreated-uid"
	r, native := newCertificateReconciler(t, primary, east)
	r.nativeClient = native
	r.signerSecret = client.ObjectKey{Namespace: "signers", Name: "cluster-proxy-signer"}
	secrets := native.CoreV1().Secrets(r.signerSecret.Namespace)

	// east reconciles first, before the new default configuration processes its event.
	requireNoError(t, r.ensureBasicResources(ctx, east))
	restored, err := secrets.Get(ctx, r.signerSecret.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, []metav1.OwnerReference{*selfsigned.NewOwnerReferenceFromConfig(primary)}, restored.OwnerReferences)
	assert.Equal(t, r.SelfSigner.CAData(), restored.Data[selfsigned.TLSCACert])
	_, err = tls.X509KeyPair(restored.Data[selfsigned.TLSCACert], restored.Data[selfsigned.TLSCAKey])
	requireNoError(t, err)

	requireNoError(t, r.Delete(ctx, east))
	native.ClearActions()
	requireNoError(t, r.ensureBasicResources(ctx, primary))
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

func TestSignerWaitsForActiveDefaultConfiguration(t *testing.T) {
	ctx := context.Background()
	east := newCertificateConfig("east")
	r, native := newCertificateReconciler(t, east)
	r.nativeClient = native
	r.signerSecret = client.ObjectKey{Namespace: "signers", Name: "cluster-proxy-signer"}
	secrets := native.CoreV1().Secrets(r.signerSecret.Namespace)

	requireNoError(t, r.ensureBasicResources(ctx, east))
	_, err := secrets.Get(ctx, r.signerSecret.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))

	primary := newCertificateConfig(common.AddonName)
	primary.Finalizers = []string{"example.com/hold"}
	requireNoError(t, r.Create(ctx, primary))
	requireNoError(t, r.Delete(ctx, primary))
	requireNoError(t, r.ensureBasicResources(ctx, east))
	_, err = secrets.Get(ctx, r.signerSecret.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestReconcileProtectsHubServiceAccountOnUpgrade(t *testing.T) {
	ctx := context.Background()
	cfg := newCertificateConfig(common.AddonName)
	r, native := newCertificateReconciler(t, cfg)
	r.nativeClient = native
	r.hubNamespace = cfg.Spec.ProxyServer.Namespace
	accounts := native.CoreV1().ServiceAccounts(r.hubNamespace)
	account := newServiceAccount(cfg)
	hash, err := renderedResourceHash(account)
	requireNoError(t, err)
	// The old controller may have replaced the Helm annotations with its own.
	account.Annotations = map[string]string{
		common.AnnotationKeyConfigurationGeneration: "1",
		common.AnnotationKeyRenderedHash:            hash,
	}
	unrelated := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "external", UID: "other"}
	account.OwnerReferences = append(account.OwnerReferences, unrelated)
	account.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "registry"}}
	account.AutomountServiceAccountToken = ptr.To(false)
	_, err = accounts.Create(ctx, account, metav1.CreateOptions{})
	requireNoError(t, err)

	_, err = native.CoreV1().Services(r.hubNamespace).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: cfg.Spec.ProxyServer.Entrypoint.LoadBalancerService.Name},
	}, metav1.CreateOptions{})
	requireNoError(t, err)
	// Even a pending LoadBalancer must not prevent repairing the manager's account.
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	assert.ErrorContains(t, err, "external address not yet provisioned")
	updated, err := accounts.Get(ctx, account.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, []metav1.OwnerReference{unrelated}, updated.OwnerReferences)
	assert.Equal(t, account.Annotations, updated.Annotations)
	assert.Equal(t, account.ImagePullSecrets, updated.ImagePullSecrets)
	assert.Equal(t, account.AutomountServiceAccountToken, updated.AutomountServiceAccountToken)

	native.ClearActions()
	requireNoError(t, r.ensureBasicResources(ctx, cfg))
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

func TestEnsureKeepsOwnerReferencesOfPreexistingResources(t *testing.T) {
	ctx := context.Background()
	cfg := newCertificateConfig("east")
	cfg.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
	r, native := newCertificateReconciler(t, cfg)
	r.nativeClient = native
	r.hubNamespace = cfg.Spec.ProxyServer.Namespace
	account := newServiceAccount(cfg)
	account.OwnerReferences = nil
	account.Annotations = map[string]string{"meta.helm.sh/release-name": "cluster-proxy"}
	accounts := native.CoreV1().ServiceAccounts(r.hubNamespace)
	original, err := accounts.Create(ctx, account, metav1.CreateOptions{})
	requireNoError(t, err)
	requireNoError(t, r.Create(ctx, account.DeepCopy()))

	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	requireNoError(t, err)
	actual, err := accounts.Get(ctx, account.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, original, actual)
	requireNoError(t, r.Get(ctx, client.ObjectKeyFromObject(account), actual))
	assert.Equal(t, account.Annotations, actual.Annotations)
	assert.Empty(t, actual.OwnerReferences)
}

func TestEnsureOwnsResourcesItCreates(t *testing.T) {
	ctx := context.Background()
	cfg := newCertificateConfig("east")
	cfg.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
	r, native := newCertificateReconciler(t, cfg)
	r.nativeClient = native
	r.hubNamespace = "hub"

	_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
	requireNoError(t, err)
	actual := &corev1.ServiceAccount{}
	requireNoError(t, r.Get(ctx, client.ObjectKeyFromObject(newServiceAccount(cfg)), actual))
	assert.Equal(t, []metav1.OwnerReference{newOwnerReference(cfg)}, actual.OwnerReferences)
}

func TestProxyCertificatesFollowRecreatedConfiguration(t *testing.T) {
	ctx := context.Background()
	cfg := newCertificateConfig(common.AddonName)
	cfg.UID = "recreated-uid"
	cfg.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, cfg)
	// The configured owner still holds the UID captured at manager startup.
	assert.NotEqual(t, cfg.UID, r.configuredCertificateOwner.UID)
	_, err := r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	secrets := native.CoreV1().Secrets(cfg.Spec.ProxyServer.Namespace)
	list, err := secrets.List(ctx, metav1.ListOptions{})
	requireNoError(t, err)
	assert.Len(t, list.Items, 4)
	for i := range list.Items {
		secret := &list.Items[i]
		assert.True(t, metav1.IsControlledBy(secret, cfg), secret.Name)
		secret.OwnerReferences = []metav1.OwnerReference{*r.configuredCertificateOwner}
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		requireNoError(t, err)
	}
	syncCertificateCache(t, r)
	_, err = r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	for i := range list.Items {
		before := &list.Items[i]
		after, err := secrets.Get(ctx, before.Name, metav1.GetOptions{})
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(after, cfg), after.Name)
		assert.Equal(t, before.Data, after.Data)
	}
}
