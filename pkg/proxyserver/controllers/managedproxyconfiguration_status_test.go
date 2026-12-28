package controllers

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
)

func TestTransientFailurePreservesOnlyTheDeployedGeneration(t *testing.T) {
	r, config, native := newStatusReconciler(t)
	ctx := t.Context()
	key := client.ObjectKeyFromObject(config)
	// Earlier releases wrote a True condition without observedGeneration.
	config.Status.Conditions = []metav1.Condition{{
		Type: proxyv1alpha1.ConditionTypeProxyServerDeployed, Status: metav1.ConditionTrue,
	}}
	requireNoError(t, r.Status().Update(ctx, config))
	deployment := newProxyServerDeployment(config, r.imagePullPolicy, nil)
	deployment.Annotations[common.AnnotationKeyConfigurationGeneration] = "1"
	_, err := native.AppsV1().Deployments(deployment.Namespace).Create(ctx, deployment, metav1.CreateOptions{})
	requireNoError(t, err)

	refresh := func(reason string, failure error) metav1.Condition {
		t.Helper()
		requireNoError(t, r.refreshStatus(ctx, config, reason, failure))
		requireNoError(t, r.Get(ctx, key, config))
		return statusCondition(t, config, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	}

	outage := errors.New("external address not yet provisioned")
	condition := refresh("EntrypointUnavailable", outage)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	assert.Contains(t, condition.Message, outage.Error())

	version := config.ResourceVersion
	refresh("EntrypointUnavailable", outage)
	assert.Equal(t, version, config.ResourceVersion, "unchanged status should not be written")

	rotation := refresh("CertificateRotationFailed", errors.New("rotation failed"))
	assert.Equal(t, metav1.ConditionTrue, rotation.Status)
	assert.Equal(t, condition.LastTransitionTime, rotation.LastTransitionTime)
	assert.NotContains(t, rotation.Message, outage.Error())
	assert.Contains(t, rotation.Message, "rotation failed")
	recovered := refresh("", nil)
	assert.NotContains(t, recovered.Message, "rotation failed")

	config.Generation++
	requireNoError(t, r.Update(ctx, config))
	assert.Equal(t, metav1.ConditionFalse, refresh("EntrypointUnavailable", outage).Status)
}

func TestDeploymentMustMatchTheCurrentConfigurationEvenAfterSuccessfulReconcile(t *testing.T) {
	r, config, _ := newStatusReconciler(t)
	config.Generation = 2
	deployment := newProxyServerDeployment(config, r.imagePullPolicy, nil)
	deployment.Annotations[common.AnnotationKeyConfigurationGeneration] = "1"

	checkPending := func() {
		t.Helper()
		r.DeploymentGetter = kubefake.NewClientset(deployment).AppsV1()
		condition, err := r.deploymentCondition(t.Context(), config, "", nil)
		requireNoError(t, err)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
	}
	checkPending()

	deployment.Annotations[common.AnnotationKeyConfigurationGeneration] = "2"
	now := metav1.Now()
	deployment.DeletionTimestamp = &now
	checkPending()
}

func TestCertificateReadFailureDoesNotBlockOtherConditions(t *testing.T) {
	r, config, native := newStatusReconciler(t)
	ctx := t.Context()
	secrets := native.CoreV1().Secrets(config.Spec.ProxyServer.Namespace)
	agent, err := secrets.Get(ctx, "agent-server", metav1.GetOptions{})
	requireNoError(t, err)
	agent.Data[corev1.TLSCertKey] = r.SelfSigner.CAData()
	_, err = secrets.Update(ctx, agent, metav1.UpdateOptions{})
	requireNoError(t, err)

	readErr := errors.New("proxy secret unavailable")
	native.PrependReactor("get", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.(ktesting.GetAction).GetName() == "proxy-server" {
			return true, nil, readErr
		}
		return false, nil, nil
	})
	rotationErr := errors.New("cannot rotate certificate")
	r.newCertRotatorFunc = func(namespace, name string, sans ...string) selfsigned.CertRotation {
		return dummyRotator{err: rotationErr}
	}
	key := client.ObjectKeyFromObject(config)
	_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	assert.ErrorIs(t, err, rotationErr)
	assert.ErrorIs(t, err, readErr)

	requireNoError(t, r.Get(ctx, key, config))
	assert.Equal(t, "CertificateRotationFailed", statusCondition(t, config, proxyv1alpha1.ConditionTypeProxyServerDeployed).Reason)
	assert.Equal(t, metav1.ConditionUnknown, statusCondition(t, config, proxyv1alpha1.ConditionTypeProxyServerSecretSigned).Status)
	assert.Equal(t, metav1.ConditionTrue, statusCondition(t, config, proxyv1alpha1.ConditionTypeAgentServerSecretSigned).Status)
}

func TestUserServerCertificateStatusDistinguishesMissingSecretFromDisabledServer(t *testing.T) {
	r, config, _ := newStatusReconciler(t)
	ctx := t.Context()
	key := client.ObjectKeyFromObject(config)
	config.Spec.UserServer = &proxyv1alpha1.ManagedProxyConfigurationUserServer{}
	requireNoError(t, r.Update(ctx, config))
	config.Status.Conditions = []metav1.Condition{{
		Type: proxyv1alpha1.ConditionTypeUserServerSecretSigned, Status: metav1.ConditionTrue,
	}}
	requireNoError(t, r.Status().Update(ctx, config))
	requireNoError(t, r.refreshStatus(ctx, config, "", nil))
	requireNoError(t, r.Get(ctx, key, config))
	condition := statusCondition(t, config, proxyv1alpha1.ConditionTypeUserServerSecretSigned)
	assert.Equal(t, metav1.ConditionFalse, condition.Status)
	assert.Equal(t, "NotYetSigned", condition.Reason)

	config.Spec.UserServer = nil
	requireNoError(t, r.Update(ctx, config))
	requireNoError(t, r.refreshStatus(ctx, config, "", nil))
	requireNoError(t, r.Get(ctx, key, config))
	assert.Nil(t, meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeUserServerSecretSigned))
}

func TestReconcileReturnsResourceAndStatusWriteErrors(t *testing.T) {
	r, config, _ := newStatusReconciler(t)
	rotationErr := errors.New("rotation failed")
	r.newCertRotatorFunc = func(namespace, name string, sans ...string) selfsigned.CertRotation {
		// A concurrent change makes the controller's status update conflict.
		config.Annotations = map[string]string{"example.com/changed": "true"}
		requireNoError(t, r.Update(t.Context(), config))
		return dummyRotator{err: rotationErr}
	}
	_, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(config)})
	assert.ErrorIs(t, err, rotationErr)
	assert.True(t, apierrors.IsConflict(err), "expected a status conflict: %v", err)
}

func newStatusReconciler(t *testing.T) (*ManagedProxyConfigurationReconciler, *proxyv1alpha1.ManagedProxyConfiguration, *kubefake.Clientset) {
	t.Helper()
	r, config, native := newCertificateRolloutReconciler(t)
	requireNoError(t, proxyv1alpha1.AddToScheme(r.Scheme()))
	config.UID = "test-proxy"
	r.DeploymentGetter = native.AppsV1()
	r.Client = fake.NewClientBuilder().WithScheme(r.Scheme()).WithStatusSubresource(config).Build()
	requireNoError(t, r.Create(t.Context(), config))
	return r, config, native
}

func statusCondition(t *testing.T, config *proxyv1alpha1.ManagedProxyConfiguration, conditionType string) metav1.Condition {
	t.Helper()
	condition := meta.FindStatusCondition(config.Status.Conditions, conditionType)
	if condition == nil {
		t.Fatalf("missing condition %s", conditionType)
	}
	assert.Equal(t, config.Generation, condition.ObservedGeneration)
	return *condition
}
