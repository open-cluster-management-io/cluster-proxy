package controllers

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/constant"
)

func (c *ManagedProxyConfigurationReconciler) refreshStatus(
	ctx context.Context,
	config *proxyv1alpha1.ManagedProxyConfiguration,
	failureReason string,
	reconcileErr error,
) error {
	updated := config.DeepCopy()
	changed := updated.Status.LastObservedGeneration != config.Generation
	updated.Status.LastObservedGeneration = config.Generation
	conditions := &updated.Status.Conditions

	// A failed read only affects the condition for that resource. Persist the other
	// observations before returning the errors for retry.
	var errs []error
	setCondition := func(condition metav1.Condition, err error) {
		if err != nil {
			errs = append(errs, err)
		}
		condition.ObservedGeneration = config.Generation
		if meta.SetStatusCondition(conditions, condition) {
			changed = true
		}
	}

	setCondition(c.deploymentCondition(ctx, config, failureReason, reconcileErr))
	namespace := config.Spec.ProxyServer.Namespace
	secrets := config.Spec.Authentication.Dump.Secrets
	setCondition(c.certificateCondition(ctx, namespace, secrets.SigningProxyServerSecretName, proxyv1alpha1.ConditionTypeProxyServerSecretSigned))
	setCondition(c.certificateCondition(ctx, namespace, secrets.SigningAgentServerSecretName, proxyv1alpha1.ConditionTypeAgentServerSecretSigned))
	if config.Spec.UserServer != nil {
		setCondition(c.certificateCondition(ctx, namespace, constant.UserServerSecretName, proxyv1alpha1.ConditionTypeUserServerSecretSigned))
	} else if meta.RemoveStatusCondition(conditions, proxyv1alpha1.ConditionTypeUserServerSecretSigned) {
		changed = true
	}

	if changed {
		errs = append(errs, c.Status().Update(ctx, updated))
	}
	return errors.Join(errs...)
}

func (c *ManagedProxyConfigurationReconciler) deploymentCondition(
	ctx context.Context,
	config *proxyv1alpha1.ManagedProxyConfiguration,
	failureReason string,
	reconcileErr error,
) (metav1.Condition, error) {
	condition := metav1.Condition{
		Type:    proxyv1alpha1.ConditionTypeProxyServerDeployed,
		Status:  metav1.ConditionFalse,
		Reason:  "NotYetDeployed",
		Message: "Waiting for the current configuration to be deployed",
	}
	if reconcileErr != nil {
		condition.Reason = failureReason
		condition.Message = reconcileErr.Error()
	}

	namespace := config.Spec.ProxyServer.Namespace
	deployment, err := c.DeploymentGetter.Deployments(namespace).Get(ctx, config.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return condition, nil
	}
	if err != nil {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "DeploymentReadFailed"
		condition.Message = fmt.Sprintf("Failed to read Deployment %s/%s", namespace, config.Name)
		return condition, err
	}
	if err := checkDeploymentOwner(deployment, config); err != nil {
		condition.Reason = "DeploymentOwnershipMismatch"
		condition.Message = err.Error()
		return condition, nil
	}

	generation := deployment.Annotations[common.AnnotationKeyConfigurationGeneration]
	if deployment.DeletionTimestamp != nil || generation != strconv.FormatInt(config.Generation, 10) {
		return condition, nil
	}
	// A failed reconcile can preserve an earlier success, but cannot establish one.
	if reconcileErr != nil && !previouslyDeployed(config) {
		return condition, nil
	}

	condition.Status = metav1.ConditionTrue
	condition.Reason = "SuccessfullyDeployed"
	condition.Message = fmt.Sprintf("Replicas: %d", deployment.Status.Replicas)
	if reconcileErr != nil {
		condition.Message += fmt.Sprintf(". %s: %v", failureReason, reconcileErr)
	}
	return condition, nil
}

func previouslyDeployed(config *proxyv1alpha1.ManagedProxyConfiguration) bool {
	previous := meta.FindStatusCondition(config.Status.Conditions, proxyv1alpha1.ConditionTypeProxyServerDeployed)
	if previous == nil || previous.Status != metav1.ConditionTrue {
		return false
	}
	// Older controllers only recorded the generation on the Deployment and the top-level status.
	generation := previous.ObservedGeneration
	if generation == 0 {
		generation = config.Status.LastObservedGeneration
	}
	return generation == 0 || generation == config.Generation
}

func (c *ManagedProxyConfigurationReconciler) certificateCondition(ctx context.Context, namespace, name, conditionType string) (metav1.Condition, error) {
	condition := metav1.Condition{Type: conditionType, Status: metav1.ConditionFalse, Reason: "NotYetSigned"}
	secret, err := c.SecretGetter.Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return condition, nil
	}
	if err != nil {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "SecretReadFailed"
		condition.Message = fmt.Sprintf("Failed to read Secret %s/%s", namespace, name)
		return condition, err
	}

	block, _ := pem.Decode(secret.Data[corev1.TLSCertKey])
	if block == nil {
		return condition, nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return condition, nil
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = "SuccessfullySigned"
	condition.Message = "Expiry:" + cert.NotAfter.String()
	return condition, nil
}
