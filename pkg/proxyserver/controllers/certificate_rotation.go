package controllers

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
	"open-cluster-management.io/sdk-go/pkg/certrotation"
)

const secretConflictReason = "SecretConflict"

type certificateTarget struct {
	secretName    string
	conditionType string
	hostNames     []string
	usage         x509.ExtKeyUsage
}

func certificateTargets(config *proxyv1alpha1.ManagedProxyConfiguration, entrypoint string) []certificateTarget {
	server := config.Spec.ProxyServer
	var hosts []string
	if signer := config.Spec.Authentication.Signer.SelfSigned; signer != nil {
		hosts = append(hosts, signer.AdditionalSANs...)
	}
	service := server.InClusterServiceName + "." + server.Namespace
	hosts = append(hosts, "127.0.0.1", "localhost", service, service+".svc")
	if server.Entrypoint != nil && server.Entrypoint.Type == proxyv1alpha1.EntryPointTypeHostname && server.Entrypoint.Hostname != nil {
		hosts = append(hosts, server.Entrypoint.Hostname.Value)
	}
	if entrypoint != "" {
		hosts = append(hosts, entrypoint)
	}

	secrets := config.Spec.Authentication.Dump.Secrets
	targets := []certificateTarget{
		{
			secretName:    secrets.SigningProxyServerSecretName,
			conditionType: proxyv1alpha1.ConditionTypeProxyServerSecretSigned,
			usage:         x509.ExtKeyUsageServerAuth,
			hostNames:     hosts,
		},
		{
			secretName:    secrets.SigningAgentServerSecretName,
			conditionType: proxyv1alpha1.ConditionTypeAgentServerSecretSigned,
			usage:         x509.ExtKeyUsageServerAuth,
			hostNames:     hosts,
		},
		{
			secretName:    secrets.SigningProxyClientSecretName,
			conditionType: proxyv1alpha1.ConditionTypeProxyClientSecretSigned,
			usage:         x509.ExtKeyUsageClientAuth,
			hostNames:     hosts,
		},
	}
	if user := config.Spec.UserServer; user != nil {
		userService := constant.UserServerServiceName + "." + server.Namespace
		userHosts := make([]string, 0, 6+len(user.AdditionalSANs))
		userHosts = append(userHosts, "127.0.0.1", "localhost", constant.UserServerServiceName,
			userService, userService+".svc", userService+".svc.cluster.local")
		targets = append(targets, certificateTarget{
			secretName:    constant.UserServerSecretName,
			conditionType: proxyv1alpha1.ConditionTypeUserServerSecretSigned,
			usage:         x509.ExtKeyUsageServerAuth,
			hostNames:     append(userHosts, user.AdditionalSANs...),
		})
	}
	return targets
}

// Match the rotator's set comparison, including canonical IP addresses.
func servingSANs(hosts []string) sets.Set[string] {
	names := sets.New[string]()
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			host = ip.String()
		}
		names.Insert(host)
	}
	return names
}

func (target certificateTarget) conflictWithTargets(targets []certificateTarget) string {
	for _, other := range targets {
		if other.secretName != target.secretName || other.conditionType == target.conditionType {
			continue
		}
		if other.usage != target.usage {
			return "is requested for both server and client authentication"
		}
		if !servingSANs(target.hostNames).Equal(servingSANs(other.hostNames)) {
			return "is requested with different subject alternative names"
		}
	}
	return ""
}

func (target certificateTarget) needsAddressForSANComparison(config *proxyv1alpha1.ManagedProxyConfiguration) bool {
	if config.Spec.UserServer == nil || target.secretName != constant.UserServerSecretName {
		return false
	}
	entrypoint := config.Spec.ProxyServer.Entrypoint
	if entrypoint == nil || entrypoint.Type != proxyv1alpha1.EntryPointTypeLoadBalancerService {
		return false
	}
	names := config.Spec.Authentication.Dump.Secrets
	return names.SigningProxyClientSecretName != target.secretName &&
		(names.SigningProxyServerSecretName == target.secretName || names.SigningAgentServerSecretName == target.secretName)
}

func (c *ManagedProxyConfigurationReconciler) rotateCertificates(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration, entrypoint string, secrets certificateSecrets) ([]metav1.Condition, error) {
	namespace := config.Spec.ProxyServer.Namespace
	targets := certificateTargets(config, entrypoint)
	conditions := secrets.conflicts
	rotated := make(map[string]metav1.Condition)
	for _, target := range targets {
		secret, ok := secrets.writable[target.secretName]
		if !ok {
			continue
		}
		if previous, ok := rotated[target.secretName]; ok {
			previous.Type = target.conditionType
			conditions = append(conditions, previous)
			continue
		}
		if target.needsAddressForSANComparison(config) {
			if conflict := target.conflictWithTargets(targets); conflict != "" {
				conditions = append(conditions, target.conflict(namespace, conflict))
				continue
			}
			var err error
			secret, err = ensureCertificateOwner(ctx, c.SecretGetter.Secrets(namespace), secret, secrets.owner)
			if err != nil {
				return conditions, err
			}
		}
		condition, err := c.rotateCertificate(ctx, config, target, secret, secrets.owner)
		if condition.Type != "" {
			conditions = append(conditions, condition)
			rotated[target.secretName] = condition
		}
		if err != nil {
			return conditions, fmt.Errorf("reconciling certificate Secret %s/%s: %w", namespace, target.secretName, err)
		}
	}
	return conditions, nil
}

func (c *ManagedProxyConfigurationReconciler) rotateCertificate(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration,
	target certificateTarget, secret *corev1.Secret, owner *metav1.OwnerReference) (metav1.Condition, error) {
	namespace := config.Spec.ProxyServer.Namespace
	secrets := c.SecretGetter.Secrets(namespace)
	lister, err := c.rotationSecretLister(secret, target)
	if err != nil {
		return metav1.Condition{}, err
	}
	rotation := certrotation.TargetRotation{
		Namespace:      namespace,
		Name:           target.secretName,
		Validity:       180 * 24 * time.Hour,
		HostNames:      target.hostNames,
		Lister:         lister,
		Client:         &certificateSecretClient{SecretInterface: secrets, observed: secret},
		OwnerReference: owner,
	}
	err = rotation.EnsureTargetCertKeyPair(c.CAPair, c.CAPair.Config.Certs, func(cert *x509.Certificate) error {
		cert.ExtKeyUsage = []x509.ExtKeyUsage{target.usage}
		return nil
	})
	if err != nil {
		return metav1.Condition{
			Type:    target.conditionType,
			Status:  metav1.ConditionFalse,
			Reason:  "CertificateRotationFailed",
			Message: fmt.Sprintf("Failed to rotate Secret %s/%s", namespace, target.secretName),
		}, err
	}
	return c.certificateCondition(ctx, config, target)
}

// The SDK checks issuer, validity and SANs, but not extended key usage. Hide
// only the incompatible certificate from the rotator, never from live readers.
func (c *ManagedProxyConfigurationReconciler) rotationSecretLister(secret *corev1.Secret, target certificateTarget) (corev1listers.SecretLister, error) {
	if secret != nil {
		if target.certificateForUsage(secret) == nil {
			secret = secret.DeepCopy()
			delete(secret.Data, corev1.TLSCertKey)
		} else if cached, err := c.SecretLister.Secrets(secret.Namespace).Get(secret.Name); err == nil &&
			cached.UID == secret.UID && cached.ResourceVersion == secret.ResourceVersion {
			return c.SecretLister, nil
		}
	}
	// An informer may still hold the previous owner's data or a deleted Secret.
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if secret != nil {
		if err := indexer.Add(secret); err != nil {
			return nil, err
		}
	}
	return corev1listers.NewSecretLister(indexer), nil
}

func (target certificateTarget) conflict(namespace, detail string) metav1.Condition {
	return metav1.Condition{
		Type:    target.conditionType,
		Status:  metav1.ConditionFalse,
		Reason:  secretConflictReason,
		Message: fmt.Sprintf("Secret %s/%s %s", namespace, target.secretName, detail),
	}
}

func leafCertificate(secret *corev1.Secret) *x509.Certificate {
	block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return cert
}

func (target certificateTarget) certificateForUsage(secret *corev1.Secret) *x509.Certificate {
	cert := leafCertificate(secret)
	if cert == nil || !slices.Contains(cert.ExtKeyUsage, target.usage) {
		return nil
	}
	return cert
}
