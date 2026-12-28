package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
)

func TestCertificateTargetsIncludeServiceAndEntrypointSANs(t *testing.T) {
	cfg := newCertificateConfig("east")
	cfg.Spec.ProxyServer.Namespace = "bar"
	cfg.Spec.ProxyServer.InClusterServiceName = "tik"
	cfg.Spec.ProxyServer.Entrypoint = &v1alpha1.ManagedProxyConfigurationProxyServerEntrypoint{
		Type:     v1alpha1.EntryPointTypeHostname,
		Hostname: &v1alpha1.EntryPointHostname{Value: "example.com"},
	}
	cfg.Spec.Authentication.Signer.SelfSigned = &v1alpha1.AuthenticationSelfSigned{AdditionalSANs: []string{"extra.test"}}
	for _, target := range certificateTargets(cfg, "foo") {
		assert.Equal(t, []string{"extra.test", "127.0.0.1", "localhost", "tik.bar", "tik.bar.svc", "example.com", "foo"}, target.hostNames)
	}
}
