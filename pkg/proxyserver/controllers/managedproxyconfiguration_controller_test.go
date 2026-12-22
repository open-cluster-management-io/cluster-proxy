package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
)

func TestRenderedResourceHashChangesWithRenderedContent(t *testing.T) {
	config := newTestConfig(3)
	baseline, err := renderedResourceHash(newProxyServerDeployment(config, "IfNotPresent", nil))
	if err != nil {
		t.Fatal(err)
	}

	changed := config.DeepCopy()
	changed.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:new"
	updated, err := renderedResourceHash(newProxyServerDeployment(changed, "IfNotPresent", nil))
	if err != nil {
		t.Fatal(err)
	}

	assert.NotEqual(t, baseline, updated)
}

func TestRenderedResourceHashChangesWithRoleRules(t *testing.T) {
	config := newTestConfig(3)
	baselineRole := newProxyServerRole(config)
	baseline, err := renderedResourceHash(baselineRole)
	if err != nil {
		t.Fatal(err)
	}

	changedRole := baselineRole.DeepCopy()
	changedRole.Rules[0].Verbs = append(changedRole.Rules[0].Verbs, "get")
	updated, err := renderedResourceHash(changedRole)
	if err != nil {
		t.Fatal(err)
	}

	assert.NotEqual(t, baseline, updated)
}

func TestRenderedResourceHashIgnoresMetadata(t *testing.T) {
	deploy := newProxyServerDeployment(newTestConfig(3), "IfNotPresent", nil)
	baseline, err := renderedResourceHash(deploy)
	if err != nil {
		t.Fatal(err)
	}

	// ensure() stamps these before the conflict retry re-hashes the resource
	deploy.Annotations[common.AnnotationKeyConfigurationGeneration] = "9"
	deploy.Annotations[common.AnnotationKeyRenderedHash] = baseline
	deploy.SetResourceVersion("42")

	stamped, err := renderedResourceHash(deploy)
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, baseline, stamped)
}

func TestEnsureUpdatesRenderedDeploymentWithoutGenerationChange(t *testing.T) {
	config := newTestConfig(3)
	config.Name = "cluster-proxy"
	config.Spec.ProxyServer.Namespace = "proxy-system"
	config.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:old"

	existing := newProxyServerDeployment(config, "IfNotPresent", nil)
	existingHash, err := renderedResourceHash(existing)
	if err != nil {
		t.Fatal(err)
	}
	existing.Annotations[common.AnnotationKeyConfigurationGeneration] = "1"
	existing.Annotations[common.AnnotationKeyRenderedHash] = existingHash

	scheme := runtime.NewScheme()
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	reconciler := &ManagedProxyConfigurationReconciler{Client: fakeClient}

	changed := config.DeepCopy()
	changed.Spec.ProxyServer.Image = "example.invalid/cluster-proxy:new"
	desired := newProxyServerDeployment(changed, "IfNotPresent", nil)
	desiredHash, err := renderedResourceHash(desired)
	if err != nil {
		t.Fatal(err)
	}

	created, updated, err := reconciler.ensure(
		1,
		appsv1.SchemeGroupVersion.WithKind("Deployment"),
		desired,
	)
	if err != nil {
		t.Fatal(err)
	}
	assert.False(t, created)
	assert.True(t, updated)

	actual := &appsv1.Deployment{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(existing), actual); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, changed.Spec.ProxyServer.Image, actual.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, desiredHash, actual.Annotations[common.AnnotationKeyRenderedHash])
}

func TestEnsureUpdatesRenderedServiceWithoutGenerationChange(t *testing.T) {
	config := newTestConfig(3)
	config.Name = "cluster-proxy"
	config.Spec.ProxyServer.Namespace = "proxy-system"
	config.Spec.ProxyServer.InClusterServiceName = "proxy-entrypoint"

	existing := newProxyService(config)
	existing.Spec.Ports[0].Port = 18090
	existingHash, err := renderedResourceHash(existing)
	if err != nil {
		t.Fatal(err)
	}
	existing.Annotations = map[string]string{
		common.AnnotationKeyConfigurationGeneration: "1",
		common.AnnotationKeyRenderedHash:            existingHash,
	}
	existing.Spec.ClusterIP = "10.0.0.42"
	existing.Spec.ClusterIPs = []string{"10.0.0.42"}
	existing.Spec.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}
	ipFamilyPolicy := corev1.IPFamilyPolicySingleStack
	existing.Spec.IPFamilyPolicy = &ipFamilyPolicy

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	reconciler := &ManagedProxyConfigurationReconciler{Client: fakeClient}

	desired := newProxyService(config)
	desiredHash, err := renderedResourceHash(desired)
	if err != nil {
		t.Fatal(err)
	}

	created, updated, err := reconciler.ensure(
		1,
		corev1.SchemeGroupVersion.WithKind("Service"),
		desired,
	)
	if err != nil {
		t.Fatal(err)
	}
	assert.False(t, created)
	assert.True(t, updated)

	actual := &corev1.Service{}
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(existing), actual); err != nil {
		t.Fatal(err)
	}
	assert.Equal(t, int32(8090), actual.Spec.Ports[0].Port)
	assert.Equal(t, existing.Spec.ClusterIP, actual.Spec.ClusterIP)
	assert.Equal(t, existing.Spec.ClusterIPs, actual.Spec.ClusterIPs)
	assert.Equal(t, existing.Spec.IPFamilies, actual.Spec.IPFamilies)
	assert.Equal(t, existing.Spec.IPFamilyPolicy, actual.Spec.IPFamilyPolicy)
	assert.Equal(t, desiredHash, actual.Annotations[common.AnnotationKeyRenderedHash])

	// API-assigned fields belong only to the update copy, not to the rendered resource.
	assert.Empty(t, desired.Spec.ClusterIP)
	assert.Empty(t, desired.Spec.ClusterIPs)
	assert.Empty(t, desired.Spec.IPFamilies)
	assert.Nil(t, desired.Spec.IPFamilyPolicy)
}

func TestOmittedEntrypointNeedsNoLoadBalancer(t *testing.T) {
	r := &ManagedProxyConfigurationReconciler{}
	address, err := r.ensureEntrypoint(newTestConfig(1))
	requireNoError(t, err)
	assert.Empty(t, address)
}

func TestEnsureEntrypointLoadBalancerAddress(t *testing.T) {
	testcases := []struct {
		name        string
		ingress     []corev1.LoadBalancerIngress
		expected    string
		expectedErr string
	}{
		{
			name:        "not yet provisioned",
			expectedErr: "external address not yet provisioned",
		},
		{
			name:     "ip",
			ingress:  []corev1.LoadBalancerIngress{{IP: "1.2.3.4"}},
			expected: "1.2.3.4",
		},
		{
			name:     "hostname",
			ingress:  []corev1.LoadBalancerIngress{{Hostname: "lb.example.com"}},
			expected: "lb.example.com",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			config := newTestConfig(3)
			config.Spec.ProxyServer.Namespace = "proxy-system"
			config.Spec.ProxyServer.Entrypoint = &proxyv1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{
				Type: proxyv1alpha1.EntryPointTypeLoadBalancerService,
				LoadBalancerService: &proxyv1alpha1.EntryPointLoadBalancerService{
					Name: "proxy-agent-entrypoint",
				},
			}

			lbSvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "proxy-system",
					Name:      "proxy-agent-entrypoint",
				},
			}
			lbSvc.Status.LoadBalancer.Ingress = tc.ingress

			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			reconciler := &ManagedProxyConfigurationReconciler{
				Client:        fake.NewClientBuilder().WithScheme(scheme).WithObjects(lbSvc.DeepCopy()).Build(),
				ServiceGetter: kubefake.NewClientset(lbSvc).CoreV1(),
			}

			entrypoint, err := reconciler.ensureEntrypoint(config)
			if len(tc.expectedErr) > 0 {
				assert.EqualError(t, err, tc.expectedErr)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.expected, entrypoint)
		})
	}
}
