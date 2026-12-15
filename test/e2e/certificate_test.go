package e2e

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/proxyagent/agent"
)

var _ = Describe("Certificate rotation Test", Label("certificate", "rotation"),
	func() {
		It("Agent certificate's signer should be custom signer", Label("certificate", "signer"),
			func() {
				Eventually(
					func() error {
						By("ManagedClusterAddon should be present firstly")
						addon := &addonapiv1beta1.ManagedClusterAddOn{}
						if err := hubRuntimeClient.Get(context.TODO(), types.NamespacedName{
							Namespace: managedClusterName,
							Name:      common.AddonName,
						}, addon); err != nil {
							return err
						}
						By("Checking the agent certificate's validity")
						cert, err := getCertificateFromSecret(addon.Status.Namespace, agent.AgentSecretName)
						if err != nil {
							return err
						}

						// Verify certificate is not expired
						now := time.Now()
						if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
							return fmt.Errorf("certificate is not valid at current time")
						}

						// Verify certificate has reasonable validity period (should be close to 180 days)
						validity := cert.NotAfter.Sub(cert.NotBefore)
						expectedValidity := time.Hour * 24 * 180
						if validity < expectedValidity-time.Hour*24 || validity > expectedValidity+time.Hour*24 {
							return fmt.Errorf("certificate validity period %v is not as expected (~180 days)", validity)
						}

						return nil
					}).
					WithTimeout(time.Minute).
					WithPolling(time.Second * 10).
					Should(Succeed())
			})

		It("should rotate both serving certificates when a SAN is added or removed", Serial, Label("san", "customization"),
			func() {
				key := types.NamespacedName{Name: "cluster-proxy"}
				config := &proxyv1alpha1.ManagedProxyConfiguration{}
				Expect(hubRuntimeClient.Get(context.TODO(), key, config)).To(Succeed())
				originalSigner := config.Spec.Authentication.Signer.SelfSigned.DeepCopy()
				originalHash := waitForProxyServerCertRollout(config.Generation, "")
				testSAN := fmt.Sprintf("rotation-%d.example.test", config.Generation)

				var rotatedHash string
				DeferCleanup(func() {
					By("Restoring the original SANs on both serving certificates")
					restored := updateServerSANs(key, originalSigner)
					waitForProxyServerCertRollout(restored.Generation, rotatedHash)
					waitForServingCertificatesAndConnectivity(restored, Not(ContainElement(testSAN)))
				})

				By("Adding a SAN to both serving certificates")
				signer := config.Spec.Authentication.Signer.SelfSigned
				if signer == nil {
					signer = &proxyv1alpha1.AuthenticationSelfSigned{}
				}
				signer.AdditionalSANs = append(signer.AdditionalSANs, testSAN)
				updated := updateServerSANs(key, signer)
				rotatedHash = waitForProxyServerCertRollout(updated.Generation, originalHash)
				waitForServingCertificatesAndConnectivity(updated, ContainElement(testSAN))
			})
	})

func updateServerSANs(
	key types.NamespacedName, signer *proxyv1alpha1.AuthenticationSelfSigned,
) *proxyv1alpha1.ManagedProxyConfiguration {
	var config *proxyv1alpha1.ManagedProxyConfiguration
	Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		config = &proxyv1alpha1.ManagedProxyConfiguration{}
		if err := hubRuntimeClient.Get(context.TODO(), key, config); err != nil {
			return err
		}
		config.Spec.Authentication.Signer.SelfSigned = signer.DeepCopy()
		return hubRuntimeClient.Update(context.TODO(), config)
	})).To(Succeed())
	return config
}

// The Pod template hash triggers a restart. The Deployment's configuration
// annotation can change without replacing any Pods.
func waitForProxyServerCertRollout(configGeneration int64, previousCertHash string) string {
	expectedGeneration := strconv.FormatInt(configGeneration, 10)
	var certHash string
	Eventually(func() error {
		deploy, err := getProxyServerDeployment()
		if err != nil {
			return err
		}
		if got := deploy.Annotations[common.AnnotationKeyConfigurationGeneration]; got != expectedGeneration {
			return fmt.Errorf("proxy-server configuration generation is %q, want %s", got, expectedGeneration)
		}
		certHash = deploy.Spec.Template.Annotations[common.AnnotationKeyServingCertHash]
		if certHash == "" {
			return fmt.Errorf("proxy-server Pod template is missing the serving certificate hash")
		}
		if certHash == previousCertHash {
			return fmt.Errorf("proxy-server serving certificate hash has not changed for configuration generation %s", expectedGeneration)
		}
		return expectProxyServerReady(deploy)
	}).WithTimeout(4 * time.Minute).WithPolling(time.Second).Should(Succeed())
	return certHash
}

func waitForServingCertificatesAndConnectivity(
	config *proxyv1alpha1.ManagedProxyConfiguration, expectedDNSNames gomegatypes.GomegaMatcher,
) {
	secrets := config.Spec.Authentication.Dump.Secrets
	Eventually(func(g Gomega) {
		for _, name := range []string{secrets.SigningAgentServerSecretName, secrets.SigningProxyServerSecretName} {
			cert, err := getCertificateFromSecret(config.Spec.ProxyServer.Namespace, name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cert.DNSNames).To(expectedDNSNames, "certificate in Secret %s", name)
		}
	}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

	waitProxyAgentReady(config, hubKubeClient)
	waitForClusterProxyKubeAPIAvailable()
}

func getCertificateFromSecret(namespace, name string) (*x509.Certificate, error) {
	secret, err := hubKubeClient.CoreV1().Secrets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	certData := secret.Data[corev1.TLSCertKey]
	if len(certData) == 0 {
		return nil, fmt.Errorf("missing tls.crt in Secret %s", name)
	}
	pemBlock, _ := pem.Decode(certData)
	if pemBlock == nil {
		return nil, fmt.Errorf("invalid certificate PEM in Secret %s", name)
	}
	cert, err := x509.ParseCertificate(pemBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("invalid certificate in Secret %s: %w", name, err)
	}
	return cert, nil
}
