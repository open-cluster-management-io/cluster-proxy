package controllers

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
)

var proxyConfigKind = proxyv1alpha1.GroupVersion.WithKind("ManagedProxyConfiguration")

// Index the outputs in this namespace once, including configurations that have
// not reconciled yet. The order in which the work queue runs must not decide ownership.
func (c *ManagedProxyConfigurationReconciler) certificateClaimants(ctx context.Context, namespace string) (map[string][]*proxyv1alpha1.ManagedProxyConfiguration, error) {
	var configs proxyv1alpha1.ManagedProxyConfigurationList
	// A stale cache could make us replace an owner that still requests the Secret.
	if err := c.configReader.List(ctx, &configs); err != nil {
		return nil, err
	}
	claimants := make(map[string][]*proxyv1alpha1.ManagedProxyConfiguration)
	for i := range configs.Items {
		cfg := &configs.Items[i]
		if cfg.Spec.ProxyServer.Namespace != namespace || !cfg.DeletionTimestamp.IsZero() {
			continue
		}
		for _, target := range certificateTargets(cfg, "") {
			claimants[target.secretName] = append(claimants[target.secretName], cfg)
		}
	}
	return claimants, nil
}

func isProxyConfigOwner(ref *metav1.OwnerReference) bool {
	if ref == nil || ref.Kind != proxyConfigKind.Kind {
		return false
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	return err == nil && gv.Group == proxyConfigKind.Group
}

// Keep the current writer if it still requests this Secret. Without an incumbent,
// prefer the oldest configuration and break creation-time ties by name.
func certificateWriter(claimants []*proxyv1alpha1.ManagedProxyConfiguration, owner *metav1.OwnerReference) *proxyv1alpha1.ManagedProxyConfiguration {
	var oldest *proxyv1alpha1.ManagedProxyConfiguration
	for _, cfg := range claimants {
		if owner != nil && owner.UID == cfg.UID && owner.Name == cfg.Name && isProxyConfigOwner(owner) {
			return cfg
		}
		if oldest == nil || cfg.CreationTimestamp.Before(&oldest.CreationTimestamp) ||
			(cfg.CreationTimestamp.Equal(&oldest.CreationTimestamp) && cfg.Name < oldest.Name) {
			oldest = cfg
		}
	}
	return oldest
}

// Check the owner on the live Secret even when reconciliation stopped before rotation.
func (c *ManagedProxyConfigurationReconciler) certificateOwnerConflict(secret *corev1.Secret, config *proxyv1alpha1.ManagedProxyConfiguration) string {
	if secret == nil {
		return ""
	}
	if !secret.DeletionTimestamp.IsZero() {
		return "is being deleted"
	}
	if secret.Type != corev1.SecretTypeTLS {
		return "is not a TLS Secret"
	}
	if !isProxyConfigOwner(c.configuredCertificateOwner) {
		return ""
	}
	if len(secret.OwnerReferences) == 0 {
		return "has no owner"
	}
	if len(secret.OwnerReferences) > 1 {
		return "has multiple owners"
	}
	current := &secret.OwnerReferences[0]
	if isProxyConfigOwner(current) && current.Name == config.Name && current.UID == config.UID {
		return ""
	}
	return "is managed by " + current.Kind + " " + current.Name
}

func (c *ManagedProxyConfigurationReconciler) certificateWriteConflict(secret *corev1.Secret, claimants []*proxyv1alpha1.ManagedProxyConfiguration,
	config *proxyv1alpha1.ManagedProxyConfiguration) (string, error) {
	var current *metav1.OwnerReference
	if secret != nil && len(secret.OwnerReferences) == 1 {
		current = &secret.OwnerReferences[0]
	}
	writer := certificateWriter(claimants, current)
	if writer == nil {
		return "", fmt.Errorf("no active configuration requests this Secret")
	}
	if writer.UID != config.UID || writer.Name != config.Name {
		return "is managed by " + writer.Name, nil
	}
	if writer.Generation != config.Generation {
		return "", fmt.Errorf("configuration %s changed during certificate rotation", config.Name)
	}

	if secret == nil || secret.Type != corev1.SecretTypeTLS || !secret.DeletionTimestamp.IsZero() {
		return c.certificateOwnerConflict(secret, config), nil
	}
	if len(secret.OwnerReferences) == 0 {
		// Verify provenance independently of expiry, SANs and usage. A certificate
		// issued by this CA can still need rotation after adoption.
		cert := leafCertificate(secret)
		if cert == nil || cert.IsCA || cert.CheckSignatureFrom(c.CAPair.Config.Certs[0]) != nil {
			return "has no owner and no certificate signed by the current CA", nil
		}
		return "", nil
	}

	// The elected writer can take over a released TLS Secret, including the
	// non-controller reference to cluster-proxy used by earlier managers.
	if isProxyConfigOwner(current) && (metav1.GetControllerOfNoCopy(secret) != nil || current.Name == constant.AddonName) {
		return "", nil
	}
	return c.certificateOwnerConflict(secret, config), nil
}

type certificateSecrets struct {
	owner *metav1.OwnerReference
	// Only the elected writer can rotate these Secrets. A nil value records
	// a missing Secret so the rotator can detect a concurrent create.
	writable  map[string]*corev1.Secret
	conflicts []metav1.Condition
}

func (c *ManagedProxyConfigurationReconciler) ensureCertificateOwners(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration) (certificateSecrets, error) {
	namespace := config.Spec.ProxyServer.Namespace
	claimants, err := c.certificateClaimants(ctx, namespace)
	if err != nil {
		return certificateSecrets{}, err
	}
	result := certificateSecrets{owner: c.configuredCertificateOwner, writable: make(map[string]*corev1.Secret)}
	if isProxyConfigOwner(result.owner) {
		result.owner = metav1.NewControllerRef(config, proxyConfigKind)
	}

	secrets := c.SecretGetter.Secrets(namespace)
	targets := certificateTargets(config, "")
	for _, target := range targets {
		name := target.secretName
		if _, seen := result.writable[name]; seen {
			continue
		}
		// If two targets depend on different sources of SANs, wait for the
		// address before changing even the shared Secret's metadata.
		waitForAddress := target.needsAddressForSANComparison(config)
		if !waitForAddress {
			if conflict := target.conflictWithTargets(targets); conflict != "" {
				result.conflicts = append(result.conflicts, target.conflict(namespace, conflict))
				continue
			}
		}
		secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			secret = nil
		} else if err != nil {
			return result, fmt.Errorf("reading certificate Secret %s/%s: %w", namespace, name, err)
		}
		conflict, err := c.certificateWriteConflict(secret, claimants[name], config)
		if err != nil {
			return result, fmt.Errorf("selecting owner for Secret %s/%s: %w", namespace, name, err)
		}
		if conflict != "" {
			result.conflicts = append(result.conflicts, target.conflict(namespace, conflict))
			continue
		}
		if !waitForAddress {
			secret, err = ensureCertificateOwner(ctx, secrets, secret, result.owner)
			if err != nil {
				return result, err
			}
		}
		result.writable[name] = secret
	}
	return result, nil
}

// The SDK can skip a valid certificate entirely, and preserves existing
// references on reissuance. Persist the controller even if no data changes.
func ensureCertificateOwner(ctx context.Context, secrets corev1client.SecretInterface, secret *corev1.Secret, owner *metav1.OwnerReference) (*corev1.Secret, error) {
	if secret == nil || !isProxyConfigOwner(owner) {
		return secret, nil
	}
	if current := metav1.GetControllerOfNoCopy(secret); current != nil && current.UID == owner.UID && current.Name == owner.Name {
		return secret, nil
	}
	secret.OwnerReferences = []metav1.OwnerReference{*owner}
	updated, err := secrets.Update(ctx, secret, metav1.UpdateOptions{})
	if err != nil {
		return nil, fmt.Errorf("updating owner of certificate Secret %s/%s: %w", secret.Namespace, secret.Name, err)
	}
	return updated, nil
}

// ApplySecret reads the Secret again before writing. A new version may have
// another owner. Reject it so the next reconcile repeats owner selection.
type certificateSecretClient struct {
	corev1client.SecretInterface
	observed *corev1.Secret
}

func (c *certificateSecretClient) Secrets(_ string) corev1client.SecretInterface {
	return c
}

func (c *certificateSecretClient) Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Secret, error) {
	current, err := c.SecretInterface.Get(ctx, name, opts)
	if err != nil {
		if c.observed == nil || !apierrors.IsNotFound(err) {
			return nil, err
		}
	} else if c.observed != nil && current.UID == c.observed.UID && current.ResourceVersion == c.observed.ResourceVersion {
		return current, nil
	}
	return nil, apierrors.NewConflict(corev1.Resource("secrets"), name, fmt.Errorf("secret changed during certificate rotation"))
}

// ApplySecret can replace a Secret when its type or data is immutable.
func (c *certificateSecretClient) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	if c.observed == nil {
		return apierrors.NewNotFound(corev1.Resource("secrets"), name)
	}
	opts.Preconditions = &metav1.Preconditions{UID: &c.observed.UID, ResourceVersion: &c.observed.ResourceVersion}
	return c.SecretInterface.Delete(ctx, name, opts)
}
