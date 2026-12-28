package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
	proxyfake "open-cluster-management.io/cluster-proxy/pkg/generated/clientset/versioned/fake"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
	"open-cluster-management.io/sdk-go/pkg/certrotation"
)

// The rotation decides whether to reissue from the informer's cache. Reconciling
// before that cache has caught up can read a Secret that is already gone and
// conclude that nothing needs to be done, which leaves the serving certificate
// missing until the Pod restarts.
func TestAfterSecretSyncWaitsForTheCache(t *testing.T) {
	native := kubefake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "addon", Name: "serving"},
	})
	factory := informers.NewSharedInformerFactory(native, 10*time.Minute)
	informer := factory.Core().V1().Secrets().Informer()

	var syncedWhenCalled bool
	wrapped := afterSecretSync(informer, reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		syncedWhenCalled = informer.HasSynced()
		return reconcile.Result{}, nil
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	factory.Start(ctx.Done())

	_, err := wrapped.Reconcile(ctx, reconcile.Request{})
	assert.NoError(t, err)
	assert.True(t, syncedWhenCalled, "the reconciler must not run before the cache has synced")
}

// A cancelled context must not be reported as a successful reconcile.
func TestAfterSecretSyncFailsWhenTheCacheNeverSyncs(t *testing.T) {
	native := kubefake.NewClientset()
	factory := informers.NewSharedInformerFactory(native, 10*time.Minute)
	informer := factory.Core().V1().Secrets().Informer()

	called := false
	wrapped := afterSecretSync(informer, reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
		called = true
		return reconcile.Result{}, nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := wrapped.Reconcile(ctx, reconcile.Request{})
	assert.Error(t, err)
	assert.False(t, called)
}

func TestServingCertificateFollowsRecreatedConfiguration(t *testing.T) {
	ctx := context.Background()
	native := kubefake.NewClientset()
	secrets := native.CoreV1().Secrets("hub")
	_, err := selfsigned.NewSelfSignerFromSecretOrGenerate(native, "hub", "signer", nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := secrets.Get(ctx, "signer", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	config := &proxyv1alpha1.ManagedProxyConfiguration{ObjectMeta: metav1.ObjectMeta{Name: constant.AddonName, UID: "first"}}
	configs := proxyfake.NewSimpleClientset(config).ProxyV1alpha1().ManagedProxyConfigurations()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	r := &reconcileServerCertificates{
		client:                fake.NewClientBuilder().WithObjects(signer).Build(),
		configs:               configs,
		signerSecretName:      signer.Name,
		signerSecretNamespace: signer.Namespace,
		serverCertRotation: &certrotation.TargetRotation{
			Name:      constant.ServerCertSecretName,
			Namespace: "hub",
			Validity:  24 * time.Hour,
			HostNames: []string{"localhost"},
			Lister:    corev1listers.NewSecretLister(indexer),
			Client:    native.CoreV1(),
		},
	}
	reconcileCert := func() *corev1.Secret {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{}); err != nil {
			t.Fatal(err)
		}
		secret, err := secrets.Get(ctx, constant.ServerCertSecretName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !assert.Equal(t, []metav1.OwnerReference{*selfsigned.NewOwnerReferenceFromConfig(config)}, secret.OwnerReferences) {
			t.FailNow()
		}
		return secret
	}
	before := reconcileCert()
	if err := indexer.Add(before); err != nil {
		t.Fatal(err)
	}
	if err := configs.Delete(ctx, config.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	config.UID = "second"
	if _, err := configs.Create(ctx, config, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// A valid certificate may still exist before garbage collection catches up.
	updated := reconcileCert()
	assert.Equal(t, before.Data, updated.Data)
	assert.Equal(t, "first", string(before.OwnerReferences[0].UID))

	// A delete event must also reissue the certificate with the new owner.
	if err := secrets.Delete(ctx, updated.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := indexer.Delete(before); err != nil {
		t.Fatal(err)
	}
	reconcileCert()
}
