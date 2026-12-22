package controllers

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	ktesting "k8s.io/client-go/testing"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
)

func TestCertificateWriterPreservesAnActiveOwner(t *testing.T) {
	east, west := newCertificateConfig("east"), newCertificateConfig("west")
	east.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	west.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	candidates := []*proxyv1alpha1.ManagedProxyConfiguration{east, west}
	assert.Same(t, west, certificateWriter(candidates, nil))
	owner := selfsigned.NewOwnerReferenceFromConfig(east)
	assert.Same(t, east, certificateWriter(candidates, owner))
	owner.UID = "deleted"
	assert.Same(t, west, certificateWriter(candidates, owner))
	west.CreationTimestamp = east.CreationTimestamp
	assert.Same(t, east, certificateWriter([]*proxyv1alpha1.ManagedProxyConfiguration{west, east}, nil))
}

func TestCertificateOwnershipAcrossNamespacesAndUpgrade(t *testing.T) {
	ctx := context.Background()
	primary, east := newCertificateConfig(constant.AddonName), newCertificateConfig("east")
	east.Spec.ProxyServer.Namespace = "east-system"
	east.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{AdditionalSANs: []string{"user.example.com"}}
	primary.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, primary, east)
	secrets := native.CoreV1().Secrets("east-system")
	_, err := r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	names := []string{"proxy-server", "agent-server", "proxy-client", constant.UserServerSecretName}
	// Reproduce the non-controller references written by an earlier manager.
	for _, name := range names {
		secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(secret, east), name)
		block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
		if block == nil {
			t.Fatalf("%s has no PEM certificate", name)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		requireNoError(t, err)
		switch name {
		case "proxy-client":
			assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, cert.ExtKeyUsage)
		case constant.UserServerSecretName:
			requireNoError(t, cert.VerifyHostname("user.example.com"))
			requireNoError(t, cert.VerifyHostname("cluster-proxy-addon-user.east-system.svc"))
		}
		secret.OwnerReferences = []metav1.OwnerReference{*selfsigned.NewOwnerReferenceFromConfig(primary)}
		secret.Labels = map[string]string{"keep": "me"}
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		requireNoError(t, err)
	}
	syncCertificateCache(t, r)
	_, err = r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	for _, name := range names {
		secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
		requireNoError(t, err)
		old, err := r.SecretLister.Secrets("east-system").Get(name)
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(secret, east), name)
		assert.Equal(t, old.Labels, secret.Labels)
		assert.Equal(t, old.Data, secret.Data)
	}

	syncCertificateCache(t, r)
	native.ClearActions()
	_, err = r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb(), "no writes expected on a repeated reconcile")
	}
}

func TestCertificateRotationRespectsExistingOwners(t *testing.T) {
	ctx := context.Background()
	east, west := newCertificateConfig("east"), newCertificateConfig("west")
	east.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, east)
	secrets := native.CoreV1().Secrets(east.Spec.ProxyServer.Namespace)
	legacy := *selfsigned.NewOwnerReferenceFromConfig(newCertificateConfig(constant.AddonName))
	foreign := legacy
	foreign.APIVersion = "other.example.com/v1"
	owners := map[string][]metav1.OwnerReference{
		"proxy-server":                {foreign},
		"agent-server":                {legacy, *metav1.NewControllerRef(west, proxyConfigKind)},
		"proxy-client":                {*metav1.NewControllerRef(west, proxyConfigKind)},
		constant.UserServerSecretName: {*selfsigned.NewOwnerReferenceFromConfig(west)},
	}
	for name, refs := range owners {
		secretType := corev1.SecretTypeTLS
		if name == "proxy-client" {
			secretType = corev1.SecretTypeOpaque
		}
		_, err := secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: east.Spec.ProxyServer.Namespace, OwnerReferences: refs,
		}, Type: secretType}, metav1.CreateOptions{})
		requireNoError(t, err)
	}
	native.ClearActions()
	conditions, err := r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	assert.Len(t, conditions, len(owners))
	for _, condition := range conditions {
		assert.Equal(t, "SecretConflict", condition.Reason)
	}
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb(), "do not write to another owner's Secret")
	}
}

func TestCertificateRotationHonorsConfiguredOwner(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner *metav1.OwnerReference
	}{
		{name: "no owner"},
		{name: "deployment owner", owner: &metav1.OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "custom", UID: "custom-uid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			config := newCertificateConfig("east")
			r, native := newCertificateReconciler(t, config)
			r.configuredCertificateOwner = tc.owner
			_, err := r.ensureRotation(ctx, config, "")
			requireNoError(t, err)
			secrets, err := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).List(ctx, metav1.ListOptions{})
			requireNoError(t, err)
			assert.Len(t, secrets.Items, 3)
			for _, secret := range secrets.Items {
				if tc.owner == nil {
					assert.Empty(t, secret.OwnerReferences)
				} else {
					assert.Equal(t, []metav1.OwnerReference{*tc.owner}, secret.OwnerReferences)
				}
			}
		})
	}
}

// A competing writer can create a Secret between owner selection and issuance.
func TestRotationDoesNotOverwriteAConcurrentCreator(t *testing.T) {
	ctx := context.Background()
	east := newCertificateConfig("east")
	r, native := newCertificateReconciler(t, east)
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: east.Spec.ProxyServer.Namespace, Name: "proxy-server",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(newCertificateConfig("west"), proxyConfigKind)},
	}, Type: corev1.SecretTypeTLS}
	created := false
	native.PrependReactor("get", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if created || action.(ktesting.GetAction).GetName() != other.Name {
			return false, nil, nil
		}
		requireNoError(t, native.Tracker().Add(other))
		created = true
		return true, nil, apierrors.NewNotFound(corev1.Resource("secrets"), other.Name)
	})
	_, err := r.ensureRotation(ctx, east, "")
	assert.True(t, apierrors.IsConflict(err), "expected a retryable conflict, got %v", err)
	actual, err := native.CoreV1().Secrets(other.Namespace).Get(ctx, other.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Empty(t, actual.Data)

	// The next election must honor the new owner, even though east is older.
	west := newCertificateConfig("west")
	west.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	requireNoError(t, r.Create(ctx, west))
	conditions, err := r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	assert.Equal(t, "SecretConflict", conditions[0].Reason)
	unchanged, err := native.CoreV1().Secrets(other.Namespace).Get(ctx, other.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, actual, unchanged)
}

func TestUpgradePreservesDefaultCertificatesStillInUse(t *testing.T) {
	ctx := context.Background()
	primary, east := newCertificateConfig(constant.AddonName), newCertificateConfig("east")
	primary.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
	east.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
	primary.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	east.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, primary, east)
	secrets := native.CoreV1().Secrets(primary.Spec.ProxyServer.Namespace)
	for _, name := range []string{"proxy-server", "agent-server", "proxy-client", constant.UserServerSecretName} {
		_, err := secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       primary.Spec.ProxyServer.Namespace,
				Name:            name,
				OwnerReferences: []metav1.OwnerReference{*selfsigned.NewOwnerReferenceFromConfig(primary)},
			},
			Type: corev1.SecretTypeTLS,
		}, metav1.CreateOptions{})
		requireNoError(t, err)
	}
	syncCertificateCache(t, r)
	native.ClearActions()
	conditions, err := r.ensureRotation(ctx, east, "east.example.com")
	requireNoError(t, err)
	for _, condition := range conditions {
		assert.Equal(t, "SecretConflict", condition.Reason)
		assert.Contains(t, condition.Message, primary.Name)
	}
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}

	_, err = r.ensureRotation(ctx, primary, "primary.example.com")
	requireNoError(t, err)
	list, err := secrets.List(ctx, metav1.ListOptions{})
	requireNoError(t, err)
	assert.Len(t, list.Items, 4)
	for i := range list.Items {
		assert.True(t, metav1.IsControlledBy(&list.Items[i], primary))
		assert.NotEmpty(t, list.Items[i].Data[corev1.TLSCertKey])
	}
}

func TestCertificateTransferBeforeGarbageCollection(t *testing.T) {
	for _, state := range []string{"deleting", "deleted", "recreated"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			east := newCertificateConfig("east")
			if state == "deleting" {
				east.Finalizers = []string{"example.com/hold"}
			}
			r, native := newCertificateReconciler(t, east)
			_, err := r.ensureRotation(ctx, east, "")
			requireNoError(t, err)
			syncCertificateCache(t, r)
			requireNoError(t, r.Delete(ctx, east))
			successor := newCertificateConfig("west")
			if state == "recreated" {
				successor = newCertificateConfig(east.Name)
				successor.UID = "replacement-uid"
			}
			requireNoError(t, r.Create(ctx, successor))

			native.ClearActions()
			conditions, err := r.ensureRotation(ctx, successor, "")
			requireNoError(t, err)
			for _, condition := range conditions {
				assert.Equal(t, metav1.ConditionTrue, condition.Status)
			}
			for _, action := range native.Actions() {
				assert.NotContains(t, []string{"create", "delete"}, action.GetVerb())
			}
			namespace := east.Spec.ProxyServer.Namespace
			secrets, err := native.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{})
			requireNoError(t, err)
			assert.Len(t, secrets.Items, 3)
			for i := range secrets.Items {
				secret := &secrets.Items[i]
				old, err := r.SecretLister.Secrets(namespace).Get(secret.Name)
				requireNoError(t, err)
				assert.True(t, metav1.IsControlledBy(secret, successor))
				assert.Equal(t, old.Data, secret.Data)
			}
		})
	}
}

func TestRotationWaitsForDeletingSecret(t *testing.T) {
	ctx := t.Context()
	west := newCertificateConfig("west")
	r, native := newCertificateReconciler(t, west)
	secrets := native.CoreV1().Secrets(west.Spec.ProxyServer.Namespace)
	now := metav1.Now()
	_, err := secrets.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "proxy-server", Namespace: west.Spec.ProxyServer.Namespace,
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(newCertificateConfig("east"), proxyConfigKind)},
			DeletionTimestamp: &now, Finalizers: []string{"example.com/hold"},
		}, Type: corev1.SecretTypeTLS,
	}, metav1.CreateOptions{})
	requireNoError(t, err)
	conditions, err := r.ensureRotation(ctx, west, "")
	requireNoError(t, err)
	assert.Equal(t, "SecretConflict", conditions[0].Reason)
	assert.Contains(t, conditions[0].Message, "being deleted")
	current, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, "east", metav1.GetControllerOf(current).Name)
	assert.Empty(t, current.Data)
}

func TestCertificateTransferReissuesOnlyForChangedUsage(t *testing.T) {
	ctx := t.Context()
	east, west := newCertificateConfig("east"), newCertificateConfig("west")
	r, native := newCertificateReconciler(t, east)
	_, err := r.ensureRotation(ctx, east, "")
	requireNoError(t, err)
	syncCertificateCache(t, r)

	// Keep the CA and SANs unchanged, but exchange the client and server roles.
	requireNoError(t, r.Delete(ctx, east))
	west.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "proxy-client"
	west.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "proxy-server"
	requireNoError(t, r.Create(ctx, west))
	conditions, err := r.ensureRotation(ctx, west, "")
	requireNoError(t, err)
	for _, condition := range conditions {
		assert.Equal(t, metav1.ConditionTrue, condition.Status)
	}

	roots := x509.NewCertPool()
	roots.AddCert(r.CAPair.Config.Certs[0])
	namespace := west.Spec.ProxyServer.Namespace
	for name, usage := range map[string]x509.ExtKeyUsage{
		"proxy-server": x509.ExtKeyUsageClientAuth,
		"proxy-client": x509.ExtKeyUsageServerAuth,
		"agent-server": x509.ExtKeyUsageServerAuth,
	} {
		old, err := r.SecretLister.Secrets(namespace).Get(name)
		requireNoError(t, err)
		secret, err := native.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(secret, west))
		for _, key := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey} {
			assert.Equal(t, name == "agent-server", bytes.Equal(old.Data[key], secret.Data[key]), "%s/%s reused", name, key)
		}
		block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
		if block == nil {
			t.Fatalf("%s has no certificate", name)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		requireNoError(t, err)
		_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{usage}})
		assert.NoError(t, err, name)
	}
	syncCertificateCache(t, r)
	native.ClearActions()
	_, err = r.ensureRotation(ctx, west, "")
	requireNoError(t, err)
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

func TestAdoptOnlyOwnerlessCertificatesSignedByCurrentCA(t *testing.T) {
	ctx := t.Context()
	cfg := newCertificateConfig("east")
	cfg.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	r, native := newCertificateReconciler(t, cfg)
	_, err := r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	secrets := native.CoreV1().Secrets(cfg.Spec.ProxyServer.Namespace)
	foreign, err := selfsigned.NewGeneratedSelfSigner()
	requireNoError(t, err)
	pair, err := foreign.CA().MakeServerCertForDuration(sets.New("localhost"), time.Hour)
	requireNoError(t, err)
	foreignCert, foreignKey, err := pair.GetPEMBytes()
	requireNoError(t, err)
	for _, name := range []string{"proxy-server", "agent-server", "proxy-client", constant.UserServerSecretName} {
		s, err := secrets.Get(ctx, name, metav1.GetOptions{})
		requireNoError(t, err)
		s.OwnerReferences = nil
		switch name {
		case "agent-server":
			s.Data[corev1.TLSCertKey], s.Data[corev1.TLSPrivateKeyKey] = foreignCert, foreignKey
		case "proxy-client":
			s.Data[corev1.TLSCertKey] = []byte("not a certificate")
		case constant.UserServerSecretName:
			s.Type = corev1.SecretTypeOpaque
		}
		_, err = secrets.Update(ctx, s, metav1.UpdateOptions{})
		requireNoError(t, err)
	}
	syncCertificateCache(t, r)
	conditions, err := r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	for _, target := range certificateTargets(cfg, "") {
		before, err := r.SecretLister.Secrets(cfg.Spec.ProxyServer.Namespace).Get(target.secretName)
		requireNoError(t, err)
		after, err := secrets.Get(ctx, target.secretName, metav1.GetOptions{})
		requireNoError(t, err)
		condition := meta.FindStatusCondition(conditions, target.conditionType)
		if !assert.NotNil(t, condition) {
			continue
		}
		if target.secretName == "proxy-server" {
			assert.True(t, metav1.IsControlledBy(after, cfg))
			assert.Equal(t, before.Data, after.Data)
			assert.Equal(t, metav1.ConditionTrue, condition.Status)
		} else {
			assert.Equal(t, "SecretConflict", condition.Reason, target.secretName)
			assert.Equal(t, before, after)
		}
	}
}

func TestOwnershipUpdateRetriesAfterConcurrentChange(t *testing.T) {
	ctx := t.Context()
	cfg := newCertificateConfig("east")
	r, native := newCertificateReconciler(t, cfg)
	_, err := r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	secrets := native.CoreV1().Secrets(cfg.Spec.ProxyServer.Namespace)
	s, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	s.OwnerReferences = nil
	s, err = secrets.Update(ctx, s, metav1.UpdateOptions{})
	requireNoError(t, err)
	changed := false
	native.PrependReactor("update", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if changed || action.(ktesting.UpdateAction).GetObject().(*corev1.Secret).Name != s.Name {
			return false, nil, nil
		}
		changed = true
		s.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "other", UID: "other"}}
		requireNoError(t, native.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), s, s.Namespace))
		return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), s.Name, errors.New("resource version changed"))
	})
	_, err = r.ensureRotation(ctx, cfg, "")
	assert.True(t, apierrors.IsConflict(err))
	conditions, err := r.ensureRotation(ctx, cfg, "")
	requireNoError(t, err)
	assert.Equal(t, "SecretConflict", conditions[0].Reason)
	actual, err := secrets.Get(ctx, s.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, s.OwnerReferences, actual.OwnerReferences)
	assert.Equal(t, s.Data, actual.Data)
}
