/*
Copyright 2024 The Open Cluster Management Authors.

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

package agent

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakekube "k8s.io/client-go/kubernetes/fake"
	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	fakeaddon "open-cluster-management.io/api/client/addon/clientset/versioned/fake"
	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	fakeruntime "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Administrator supplied arguments reach the agent manifests through a Helm
// template. Values that YAML reads as something other than a plain string must
// still arrive at the container verbatim.
func TestAdditionalArgsSurviveYAMLRendering(t *testing.T) {
	const (
		addonName   = "open-cluster-management-cluster-proxy"
		clusterName = "cluster"
	)

	// A trailing colon is the documented form of an OIDC username prefix, and a
	// value containing " #" is read as the start of a comment when unquoted.
	additionalArgs := []string{
		"--keepalive-time=30s",
		"--trailing-colon=oidc:",
	}
	additionalServiceProxyArgs := []string{
		"--oidc-username-prefix=oidc:",
		"--oidc-groups-prefix=group #1",
		"--kube-api-qps=20",
	}

	proxyConfig := newManagedProxyConfig(ManagedClusterConfigurationName, proxyv1alpha1.EntryPointTypePortForward)
	proxyConfig.Spec.ProxyAgent.AdditionalArgs = additionalArgs
	proxyConfig.Spec.ProxyAgent.AdditionalServiceProxyArgs = additionalServiceProxyArgs

	addon := newAddOn(addonName, clusterName)
	addon.Status.ConfigReferences = []addonv1beta1.ConfigReference{
		newManagedProxyConfigReference(ManagedClusterConfigurationName),
	}

	agentAddon, err := NewAgentAddon(
		&fakeSelfSigner{t: t},
		"test",
		fakeruntime.NewClientBuilder().WithObjects(proxyConfig).Build(),
		fakekube.NewSimpleClientset(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster-proxy-service-proxy-server-cert", Namespace: "test"},
			Data:       map[string][]byte{"tls.crt": []byte("testcrt"), "tls.key": []byte("testkey")},
		}),
		true,
		true,
		false,
		fakeaddon.NewSimpleClientset(),
	)
	if !assert.NoError(t, err) {
		return
	}

	manifests, err := agentAddon.Manifests(context.Background(), newCluster(clusterName, true), addon)
	if !assert.NoError(t, err) {
		return
	}

	deployment := getAgentDeployment(manifests)
	if !assert.NotNil(t, deployment) {
		return
	}

	for _, test := range []struct {
		container string
		want      []string
	}{
		{container: "proxy-agent", want: additionalArgs},
		{container: "service-proxy", want: additionalServiceProxyArgs},
	} {
		t.Run(test.container, func(t *testing.T) {
			args := containerArgsByName(deployment.Spec.Template.Spec.Containers, test.container)
			if !assert.NotNil(t, args, "container %q is missing", test.container) {
				return
			}
			for _, want := range test.want {
				assert.Contains(t, args, want)
			}
		})
	}
}

func containerArgsByName(containers []corev1.Container, name string) []string {
	for _, container := range containers {
		if container.Name == name {
			return container.Args
		}
	}
	return nil
}
