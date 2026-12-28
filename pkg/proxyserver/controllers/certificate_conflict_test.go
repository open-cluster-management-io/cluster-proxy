package controllers

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
)

func TestReconcileCertificateConflict(t *testing.T) {
	ctx := context.Background()
	primary := newCertificateConfig("cluster-proxy")
	primary.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
	east := newCertificateConfig("east")
	east.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
	east.Spec.ProxyServer.InClusterServiceName = "east-proxy"
	east.Spec.Authentication.Dump.Secrets.SigningAgentServerSecretName = "east-agent"
	east.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "east-client"
	r, native := newCertificateReconciler(t, primary, east)
	// The status reader must see the Deployment written by the controller-runtime client.
	native.PrependReactor("get", "deployments", func(action ktesting.Action) (bool, runtime.Object, error) {
		key := client.ObjectKey{Namespace: action.GetNamespace(), Name: action.(ktesting.GetAction).GetName()}
		deployment := &appsv1.Deployment{}
		return true, deployment, r.Get(ctx, key, deployment)
	})
	secrets := r.SecretGetter.Secrets(east.Spec.ProxyServer.Namespace)
	run := func(cfg *proxyv1alpha1.ManagedProxyConfiguration) reconcile.Result {
		t.Helper()
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
		requireNoError(t, err)
		syncCertificateCache(t, r)
		requireNoError(t, r.Get(ctx, client.ObjectKeyFromObject(cfg), cfg))
		return result
	}
	// The losing configuration reconciles first. It must leave the shared name free.
	assert.Equal(t, time.Minute, run(east).RequeueAfter)
	_, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	assert.Zero(t, run(primary))
	before, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)

	assert.Equal(t, time.Minute, run(east).RequeueAfter)
	after, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, before.ResourceVersion, after.ResourceVersion)
	assert.True(t, bytes.Equal(before.Data[corev1.TLSCertKey], after.Data[corev1.TLSCertKey]))
	assert.Equal(t, before.OwnerReferences, after.OwnerReferences)
	cond := meta.FindStatusCondition(east.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerSecretSigned)
	if !assert.NotNil(t, cond) {
		return
	}
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "SecretConflict", cond.Reason)
	assert.Contains(t, cond.Message, "proxy-system/proxy-server")
	assert.Contains(t, cond.Message, primary.Name)
	assert.True(t, meta.IsStatusConditionTrue(east.Status.Conditions, proxyv1alpha1.ConditionTypeAgentServerSecretSigned))
	deploymentKey := types.NamespacedName{Namespace: east.Spec.ProxyServer.Namespace, Name: east.Name}
	assert.True(t, apierrors.IsNotFound(r.Get(ctx, deploymentKey, &appsv1.Deployment{})))
	eastClientSecret, err := secrets.Get(ctx, "east-client", metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, metav1.IsControlledBy(eastClientSecret, east))
	assert.Equal(t, corev1.SecretTypeTLS, eastClientSecret.Type)

	east.Generation++
	east.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "east-proxy"
	requireNoError(t, r.Update(ctx, east))
	assert.Zero(t, run(east))
	assert.True(t, meta.IsStatusConditionTrue(east.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerSecretSigned))
	deployed := getCertificateRolloutDeployment(t, r, east)
	assert.Equal(t, metav1.ConditionTrue, statusCondition(t, east, proxyv1alpha1.ConditionTypeProxyServerDeployed).Status)

	// An edit that reintroduces a conflict must leave the running Deployment intact.
	east.Generation++
	east.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "proxy-client"
	east.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:blocked"
	requireNoError(t, r.Update(ctx, east))
	assert.Equal(t, time.Minute, run(east).RequeueAfter)
	assert.Equal(t, east.Generation, east.Status.LastObservedGeneration)
	blocked := statusCondition(t, east, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	assert.Equal(t, metav1.ConditionFalse, blocked.Status)
	assert.Equal(t, "SecretConflict", blocked.Reason)
	assert.Equal(t, "SecretConflict", statusCondition(t, east, proxyv1alpha1.ConditionTypeProxyClientSecretSigned).Reason)
	version := east.ResourceVersion
	assert.Equal(t, time.Minute, run(east).RequeueAfter)
	assert.Equal(t, version, east.ResourceVersion)
	assert.Equal(t, deployed, getCertificateRolloutDeployment(t, r, east))

	// An earlier failure must not report the other configuration's certificate as ours.
	requireNoError(t, r.refreshStatus(ctx, east, "EntrypointUnavailable", errors.New("no address"), nil))
	requireNoError(t, r.Get(ctx, client.ObjectKeyFromObject(east), east))
	assert.Equal(t, "SecretConflict", statusCondition(t, east, proxyv1alpha1.ConditionTypeProxyClientSecretSigned).Reason)

	// The owner switches names. The old Secret still exists with its original controller.
	primary.Generation++
	primary.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "primary-client"
	requireNoError(t, r.Update(ctx, primary))
	assert.Zero(t, run(primary))
	assert.Zero(t, run(east))
	assert.True(t, meta.IsStatusConditionTrue(east.Status.Conditions, proxyv1alpha1.ConditionTypeProxyClientSecretSigned))
	replacement, err := secrets.Get(ctx, "proxy-client", metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, metav1.IsControlledBy(replacement, east))
	assert.Equal(t, metav1.ConditionTrue, statusCondition(t, east, proxyv1alpha1.ConditionTypeProxyServerDeployed).Status)
	recovered := getCertificateRolloutDeployment(t, r, east)
	assert.Equal(t, east.Spec.ProxyServer.Image, recovered.Spec.Template.Spec.Containers[0].Image)
	version = east.ResourceVersion
	assert.Zero(t, run(east))
	assert.Equal(t, version, east.ResourceVersion)
	assert.Equal(t, recovered, getCertificateRolloutDeployment(t, r, east))
}

func TestReconcileDoesNotDeployAfterFailedCertificateReissue(t *testing.T) {
	ctx := t.Context()
	config := newCertificateConfig("west")
	config.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
	r, native := newCertificateReconciler(t, config)
	_, err := r.ensureRotation(ctx, config, "")
	requireNoError(t, err)
	syncCertificateCache(t, r)

	config.Generation++
	config.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "proxy-client"
	config.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "new-client"
	requireNoError(t, r.Update(ctx, config))
	denied := errors.New("cannot update certificate")
	native.PrependReactor("update", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, denied
	})

	key := client.ObjectKeyFromObject(config)
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	assert.ErrorIs(t, err, denied)
	requireNoError(t, r.Get(ctx, key, config))
	for _, name := range []string{proxyv1alpha1.ConditionTypeProxyServerSecretSigned, proxyv1alpha1.ConditionTypeProxyServerDeployed} {
		condition := statusCondition(t, config, name)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, "CertificateRotationFailed", condition.Reason)
	}
	deploymentKey := client.ObjectKey{Namespace: config.Spec.ProxyServer.Namespace, Name: config.Name}
	assert.True(t, apierrors.IsNotFound(r.Get(ctx, deploymentKey, &appsv1.Deployment{})))
}

func TestConflictingKeyUsagesDoNotRotateTheSameSecretTwice(t *testing.T) {
	config := newCertificateConfig("west")
	config.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "proxy-server"
	r, native := newCertificateReconciler(t, config)
	conditions, err := r.ensureRotation(t.Context(), config, "")
	requireNoError(t, err)
	for _, name := range []string{proxyv1alpha1.ConditionTypeProxyClientSecretSigned, proxyv1alpha1.ConditionTypeProxyServerSecretSigned} {
		condition := meta.FindStatusCondition(conditions, name)
		if assert.NotNil(t, condition) {
			assert.Equal(t, "SecretConflict", condition.Reason)
		}
	}
	_, err = native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace).Get(t.Context(), "proxy-server", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestConflictingServingSANsPreserveSecretAndDeployment(t *testing.T) {
	for _, condition := range []string{proxyv1alpha1.ConditionTypeProxyServerSecretSigned, proxyv1alpha1.ConditionTypeAgentServerSecretSigned} {
		t.Run(condition, func(t *testing.T) {
			ctx := t.Context()
			cfg := newCertificateConfig("west")
			cfg.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
			cfg.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
			r, native := newCertificateReconciler(t, cfg)
			key := client.ObjectKeyFromObject(cfg)
			run := func() reconcile.Result {
				t.Helper()
				result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				requireNoError(t, err)
				syncCertificateCache(t, r)
				requireNoError(t, r.Get(ctx, key, cfg))
				return result
			}
			assert.Zero(t, run())
			deployed := getCertificateRolloutDeployment(t, r, cfg)
			original := cfg.Spec.Authentication.Dump.Secrets
			if condition == proxyv1alpha1.ConditionTypeProxyServerSecretSigned {
				cfg.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = constant.UserServerSecretName
			} else {
				cfg.Spec.Authentication.Dump.Secrets.SigningAgentServerSecretName = constant.UserServerSecretName
			}
			cfg.Generation++
			cfg.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:next"
			requireNoError(t, r.Update(ctx, cfg))
			native.ClearActions()
			for range 2 {
				assert.Equal(t, time.Minute, run().RequeueAfter)
				for _, name := range []string{condition, proxyv1alpha1.ConditionTypeUserServerSecretSigned, proxyv1alpha1.ConditionTypeProxyServerDeployed} {
					blocked := statusCondition(t, cfg, name)
					assert.Equal(t, metav1.ConditionFalse, blocked.Status)
					assert.Equal(t, "SecretConflict", blocked.Reason)
					assert.Contains(t, blocked.Message, constant.UserServerSecretName)
				}
				assert.True(t, meta.IsStatusConditionTrue(cfg.Status.Conditions, proxyv1alpha1.ConditionTypeProxyClientSecretSigned))
				assert.Equal(t, deployed, getCertificateRolloutDeployment(t, r, cfg))
			}
			for _, action := range native.Actions() {
				if action.GetResource().Resource == "secrets" {
					assert.Contains(t, []string{"get", "list"}, action.GetVerb())
				}
			}
			cfg.Spec.Authentication.Dump.Secrets = original
			cfg.Generation++
			requireNoError(t, r.Update(ctx, cfg))
			assert.Zero(t, run())
			assert.True(t, meta.IsStatusConditionTrue(cfg.Status.Conditions, condition))
			assert.True(t, meta.IsStatusConditionTrue(cfg.Status.Conditions, proxyv1alpha1.ConditionTypeUserServerSecretSigned))
			assert.Equal(t, cfg.Spec.ProxyServer.Image, getCertificateRolloutDeployment(t, r, cfg).Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestServingSecretCanBeSharedWithEquivalentSANs(t *testing.T) {
	cfg := newCertificateConfig("west")
	cfg.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = constant.UserServerSecretName
	cfg.Spec.ProxyServer.InClusterServiceName = constant.UserServerServiceName
	service := constant.UserServerServiceName + "." + cfg.Spec.ProxyServer.Namespace
	cfg.Spec.Authentication.Signer.SelfSigned = &proxyv1alpha1.AuthenticationSelfSigned{
		AdditionalSANs: []string{service + ".svc.cluster.local", constant.UserServerServiceName, "localhost", "2001:db8::1"},
	}
	cfg.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{AdditionalSANs: []string{"2001:db8::01", "lb.example.com"}}
	r, native := newCertificateReconciler(t, cfg)
	ctx := t.Context()
	conditions, err := r.ensureRotation(ctx, cfg, "lb.example.com")
	requireNoError(t, err)
	for _, name := range []string{proxyv1alpha1.ConditionTypeProxyServerSecretSigned, proxyv1alpha1.ConditionTypeUserServerSecretSigned} {
		assert.True(t, meta.IsStatusConditionTrue(conditions, name))
	}

	// A different address makes the two requests incompatible. Preserve the
	// legacy owner until the full SANs match again.
	secrets := native.CoreV1().Secrets(cfg.Spec.ProxyServer.Namespace)
	shared, err := secrets.Get(ctx, constant.UserServerSecretName, metav1.GetOptions{})
	requireNoError(t, err)
	shared.OwnerReferences = []metav1.OwnerReference{*r.configuredCertificateOwner}
	shared, err = secrets.Update(ctx, shared, metav1.UpdateOptions{})
	requireNoError(t, err)
	conditions, err = r.ensureRotation(ctx, cfg, "other.example.com")
	requireNoError(t, err)
	for _, name := range []string{proxyv1alpha1.ConditionTypeProxyServerSecretSigned, proxyv1alpha1.ConditionTypeUserServerSecretSigned} {
		assert.True(t, meta.IsStatusConditionFalse(conditions, name))
	}
	unchanged, err := secrets.Get(ctx, shared.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.Equal(t, shared, unchanged)
	_, err = r.ensureRotation(ctx, cfg, "lb.example.com")
	requireNoError(t, err)
	adopted, err := secrets.Get(ctx, shared.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, metav1.IsControlledBy(adopted, cfg))
	assert.Equal(t, shared.Data, adopted.Data)
}

func TestReconcileOwnershipWhileWaitingForLoadBalancer(t *testing.T) {
	ctx := t.Context()
	cfg := newCertificateConfig("west")
	r, native := newCertificateReconciler(t, cfg)
	_, err := r.ensureRotation(ctx, cfg, "old.example.com")
	requireNoError(t, err)
	ns := cfg.Spec.ProxyServer.Namespace
	secrets := native.CoreV1().Secrets(ns)
	s, err := secrets.Get(ctx, "proxy-server", metav1.GetOptions{})
	requireNoError(t, err)
	s.OwnerReferences = []metav1.OwnerReference{*r.configuredCertificateOwner}
	s.UID = "existing-uid"
	s.Labels = map[string]string{"keep": "yes"}
	s.Annotations = map[string]string{"keep": "yes"}
	s, err = secrets.Update(ctx, s, metav1.UpdateOptions{})
	requireNoError(t, err)
	requireNoError(t, secrets.Delete(ctx, "agent-server", metav1.DeleteOptions{}))
	// Both creation timestamps are equal, so east wins the missing Secret by name.
	east := newCertificateConfig("east")
	east.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "east-server"
	east.Spec.Authentication.Dump.Secrets.SigningProxyClientSecretName = "east-client"
	requireNoError(t, r.Create(ctx, east))
	_, err = native.CoreV1().Services(ns).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: cfg.Spec.ProxyServer.Entrypoint.LoadBalancerService.Name, Namespace: ns,
	}}, metav1.CreateOptions{})
	requireNoError(t, err)
	key := client.ObjectKeyFromObject(cfg)
	run := func() {
		t.Helper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		assert.ErrorContains(t, err, "external address not yet provisioned")
		requireNoError(t, r.Get(ctx, key, cfg))
	}
	run()
	current, err := secrets.Get(ctx, s.Name, metav1.GetOptions{})
	requireNoError(t, err)
	assert.True(t, metav1.IsControlledBy(current, cfg))
	assert.Equal(t, s.UID, current.UID)
	assert.Equal(t, s.Labels, current.Labels)
	assert.Equal(t, s.Annotations, current.Annotations)
	assert.Equal(t, s.Data, current.Data)
	assert.Equal(t, "EntrypointUnavailable", statusCondition(t, cfg, proxyv1alpha1.ConditionTypeProxyServerDeployed).Reason)
	assert.Equal(t, "SuccessfullySigned", statusCondition(t, cfg, proxyv1alpha1.ConditionTypeProxyServerSecretSigned).Reason)
	assert.Equal(t, "SecretConflict", statusCondition(t, cfg, proxyv1alpha1.ConditionTypeAgentServerSecretSigned).Reason)
	_, err = secrets.Get(ctx, "agent-server", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))

	version := cfg.ResourceVersion
	native.ClearActions()
	run()
	assert.Equal(t, version, cfg.ResourceVersion)
	for _, action := range native.Actions() {
		assert.Equal(t, "get", action.GetVerb())
	}
}

func TestConfigurationsSwapServingSecretsBeforeOldDeploymentsChange(t *testing.T) {
	ctx := t.Context()
	east, west := newCertificateConfig("east"), newCertificateConfig("west")
	for _, cfg := range []*proxyv1alpha1.ManagedProxyConfiguration{east, west} {
		cfg.Spec.ProxyServer.Entrypoint.Type = proxyv1alpha1.EntryPointTypePortForward
		cfg.Spec.ProxyServer.InClusterServiceName = cfg.Name
		cfg.Spec.Authentication.Dump.Secrets = proxyv1alpha1.CertificateSigningSecrets{
			SigningProxyServerSecretName: cfg.Name + "-server",
			SigningAgentServerSecretName: cfg.Name + "-agent",
			SigningProxyClientSecretName: cfg.Name + "-client",
		}
	}
	r, native := newCertificateReconciler(t, east, west)
	run := func(cfg *proxyv1alpha1.ManagedProxyConfiguration) {
		t.Helper()
		key := client.ObjectKeyFromObject(cfg)
		result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		requireNoError(t, err)
		assert.Zero(t, result)
		requireNoError(t, r.Get(ctx, key, cfg))
	}
	run(east)
	run(west)
	oldWest := getCertificateRolloutDeployment(t, r, west)
	east.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "west-server"
	west.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName = "east-server"
	for _, cfg := range []*proxyv1alpha1.ManagedProxyConfiguration{east, west} {
		cfg.Generation++
		requireNoError(t, r.Update(ctx, cfg))
	}
	run(east)
	assert.Equal(t, oldWest, getCertificateRolloutDeployment(t, r, west))
	run(west)
	for _, cfg := range []*proxyv1alpha1.ManagedProxyConfiguration{east, west} {
		name := cfg.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName
		s, err := native.CoreV1().Secrets(cfg.Spec.ProxyServer.Namespace).Get(ctx, name, metav1.GetOptions{})
		requireNoError(t, err)
		assert.True(t, metav1.IsControlledBy(s, cfg))
		deployment := getCertificateRolloutDeployment(t, r, cfg)
		assert.Contains(t, deployment.Spec.Template.Spec.Volumes, corev1.Volume{
			Name:         "proxy-server-certs",
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: name}},
		})
		cert := leafCertificate(s)
		if assert.NotNil(t, cert) {
			assert.NoError(t, cert.VerifyHostname(cfg.Name+"."+cfg.Spec.ProxyServer.Namespace+".svc"))
		}
	}
}
