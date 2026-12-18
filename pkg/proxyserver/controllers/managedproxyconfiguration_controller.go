package controllers

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	addonutils "open-cluster-management.io/addon-framework/pkg/utils"
	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
	"open-cluster-management.io/cluster-proxy/pkg/common"
	"open-cluster-management.io/cluster-proxy/pkg/proxyserver/operator/authentication/selfsigned"
	"open-cluster-management.io/cluster-proxy/pkg/util"
	sdktls "open-cluster-management.io/sdk-go/pkg/tls"

	"github.com/openshift/library-go/pkg/crypto"
	"github.com/openshift/library-go/pkg/operator/events"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	informercorev1 "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	appsv1client "k8s.io/client-go/kubernetes/typed/apps/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

var _ reconcile.Reconciler = &ManagedProxyConfigurationReconciler{}

var log = ctrl.Log.WithName("ClusterManagementAddonReconciler")

func RegisterClusterManagementAddonReconciler(
	mgr manager.Manager,
	selfSigner selfsigned.SelfSigner,
	nativeClient kubernetes.Interface,
	secretInformer informercorev1.SecretInformer,
	imagePullPolicy string,
	ownerReference *metav1.OwnerReference,
	hubNamespace string,
	signerSecret types.NamespacedName,
	tlsConfig *sdktls.TLSConfig,
) error {
	r := &ManagedProxyConfigurationReconciler{
		Client:                     mgr.GetClient(),
		configReader:               mgr.GetAPIReader(),
		SelfSigner:                 selfSigner,
		CAPair:                     selfSigner.CA(),
		configuredCertificateOwner: ownerReference,
		nativeClient:               nativeClient,
		hubNamespace:               hubNamespace,
		signerSecret:               signerSecret,
		SecretLister:               secretInformer.Lister(),
		SecretGetter:               nativeClient.CoreV1(),
		ServiceGetter:              nativeClient.CoreV1(),
		DeploymentGetter:           nativeClient.AppsV1(),
		EventRecorder:              events.NewInMemoryRecorder("ClusterManagementAddonReconciler", clock.RealClock{}),
		imagePullPolicy:            imagePullPolicy,
		tlsConfig:                  tlsConfig,
	}
	return r.SetupWithManager(mgr, secretInformer.Informer())
}

type ManagedProxyConfigurationReconciler struct {
	client.Client
	SelfSigner       selfsigned.SelfSigner
	CAPair           *crypto.CA
	SecretLister     corev1listers.SecretLister
	SecretGetter     corev1client.SecretsGetter
	DeploymentGetter appsv1client.DeploymentsGetter
	ServiceGetter    corev1client.ServicesGetter
	EventRecorder    events.Recorder

	configReader               client.Reader
	configuredCertificateOwner *metav1.OwnerReference
	nativeClient               kubernetes.Interface
	hubNamespace               string
	signerSecret               types.NamespacedName
	imagePullPolicy            string
	tlsConfig                  *sdktls.TLSConfig
}

func (c *ManagedProxyConfigurationReconciler) SetupWithManager(mgr ctrl.Manager, secretInformer ctrlcache.Informer) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&proxyv1alpha1.ManagedProxyConfiguration{}).
		// Reuse the cert rotation informer instead of creating another cluster-wide Secret cache.
		WatchesRawSource(&source.Informer{
			Informer: secretInformer,
			Handler:  managedProxyConfigurationOwnerHandler(mgr.GetScheme(), mgr.GetRESTMapper()),
		}).
		Complete(c)
}

func managedProxyConfigurationOwnerHandler(scheme *runtime.Scheme, mapper meta.RESTMapper) handler.EventHandler {
	// Include legacy certificates and other resources with non-controller owner references.
	return handler.EnqueueRequestForOwner(scheme, mapper, &proxyv1alpha1.ManagedProxyConfiguration{})
}

func (c *ManagedProxyConfigurationReconciler) Reconcile(ctx context.Context, request reconcile.Request) (reconcile.Result, error) {
	log.Info("Start reconcile", "name", request.Name)

	// get the related proxy configuration
	config := &proxyv1alpha1.ManagedProxyConfiguration{}
	if err := c.Get(ctx, types.NamespacedName{Name: request.Name}, config); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}

	certificates, failureReason, reconcileErr := c.reconcileResources(ctx, config)
	statusErr := c.refreshStatus(ctx, config, failureReason, reconcileErr, certificates)
	if failureReason == secretConflictReason && statusErr == nil {
		// Another configuration can release a Secret without triggering our watch.
		return reconcile.Result{RequeueAfter: time.Minute}, nil
	}
	return reconcile.Result{}, errors.Join(reconcileErr, statusErr)
}

func (c *ManagedProxyConfigurationReconciler) reconcileResources(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration) ([]metav1.Condition, string, error) {
	if err := c.ensureBasicResources(ctx, config); err != nil {
		return nil, "ResourcePreparationFailed", err
	}
	secrets, err := c.ensureCertificateOwners(ctx, config)
	if err != nil {
		return secrets.conflicts, "CertificateRotationFailed", err
	}
	entrypoint, err := c.ensureEntrypoint(config)
	if err != nil {
		return secrets.conflicts, "EntrypointUnavailable", err
	}
	certificates, err := c.rotateCertificates(ctx, config, entrypoint, secrets)
	if err != nil {
		return certificates, "CertificateRotationFailed", err
	}
	for _, condition := range certificates {
		if condition.Reason == secretConflictReason {
			return certificates, secretConflictReason, errors.New(condition.Message)
		}
		if condition.Status != metav1.ConditionTrue {
			return certificates, "CertificateRotationFailed", fmt.Errorf("certificate not ready: %s", condition.Type)
		}
	}

	modified, err := c.deployProxyServer(config)
	if err != nil {
		return certificates, "DeploymentFailed", fmt.Errorf("failed to deploy proxy server: %w", err)
	}
	if !modified {
		klog.Infof("Proxy server resources are up-to-date")
	}
	return certificates, "", nil
}

func (c *ManagedProxyConfigurationReconciler) deployProxyServer(config *proxyv1alpha1.ManagedProxyConfiguration) (bool, error) {
	caData := c.SelfSigner.CAData()
	certHash, err := c.proxyServerCertificateHash(config, caData)
	if err != nil {
		return false, err
	}
	deployment := newProxyServerDeployment(config, c.imagePullPolicy, c.tlsConfig)
	// The proxy-server loads its certificates at startup, so Secret updates must change the Pod template.
	deployment.Spec.Template.Annotations = map[string]string{common.AnnotationKeyServingCertHash: certHash}

	var resources []client.Object
	// Helm manages the ServiceAccount shared by the hub components.
	if config.Spec.ProxyServer.Namespace != c.hubNamespace {
		resources = append(resources, newServiceAccount(config))
	}
	resources = append(resources,
		newProxyService(config),
		newProxySecret(config, caData),
		deployment,
		newProxyServerRole(config),
		newProxyServerRoleBinding(config),
	)
	anyCreated := false
	createdKinds := sets.NewString()
	anyUpdated := false
	updatedKinds := sets.NewString()
	for _, resource := range resources {
		gvks, _, err := c.Scheme().ObjectKinds(resource)
		if err != nil {
			return false, err
		}
		if len(gvks) != 1 {
			return false, fmt.Errorf("invalid gvks received: %v", gvks)
		}
		gvk := gvks[0]

		created, updated, err := c.ensure(config, gvk, resource)
		if err != nil {
			return false, err
		}
		if created {
			createdKinds.Insert(gvk.Kind)
		}
		if updated {
			updatedKinds.Insert(gvk.Kind)
		}
		anyCreated = anyCreated || created
		anyUpdated = anyUpdated || updated
	}
	if anyCreated {
		c.EventRecorder.ForComponent("ClusterManagementAddonReconciler").
			Eventf("ProxyServerCreated", "Resources are created: %v", createdKinds)
	}
	if anyUpdated {
		c.EventRecorder.ForComponent("ClusterManagementAddonReconciler").
			Eventf("ProxyServerUpdated", "Resources are updated: %v", updatedKinds)
	}
	return anyCreated || anyUpdated, nil
}

func (c *ManagedProxyConfigurationReconciler) proxyServerCertificateHash(config *proxyv1alpha1.ManagedProxyConfiguration, caData []byte) (string, error) {
	if len(caData) == 0 {
		return "", errors.New("proxy-server CA certificate is empty")
	}
	certificateData := [][]byte{caData}
	namespace := config.Spec.ProxyServer.Namespace
	for _, name := range []string{
		config.Spec.Authentication.Dump.Secrets.SigningProxyServerSecretName,
		config.Spec.Authentication.Dump.Secrets.SigningAgentServerSecretName,
	} {
		// Rotation writes through this client; the informer may still contain the previous certificate.
		secret, err := c.SecretGetter.Secrets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("failed to get serving certificate secret %q/%q: %w", namespace, name, err)
		}
		for _, key := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey} {
			if len(secret.Data[key]) == 0 {
				return "", fmt.Errorf("serving certificate secret %q/%q has no %s", namespace, name, key)
			}
			certificateData = append(certificateData, secret.Data[key])
		}
	}
	data, err := json.Marshal(certificateData)
	if err != nil {
		return "", fmt.Errorf("failed to encode proxy-server certificates: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (c *ManagedProxyConfigurationReconciler) ensure(config *proxyv1alpha1.ManagedProxyConfiguration, gvk schema.GroupVersionKind, resource client.Object) (bool, bool, error) {
	// hashing the rendered resource so that operator-side changes are applied even when the
	// generation is unchanged. metadata is excluded to keep the hash stable on the retry below.
	renderedHash, err := renderedResourceHash(resource)
	if err != nil {
		return false, false, fmt.Errorf("failed hashing rendered resource kind: %s: %w", gvk.Kind, err)
	}

	annotations := resource.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	annotations[common.AnnotationKeyConfigurationGeneration] = strconv.FormatInt(config.Generation, 10)
	annotations[common.AnnotationKeyRenderedHash] = renderedHash
	resource.SetAnnotations(annotations)

	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(gvk)
	key := client.ObjectKeyFromObject(resource)
	err = c.Get(context.TODO(), key, current)
	if apierrors.IsNotFound(err) {
		// If a concurrent create wins, retry with a fresh read before considering an update.
		if err := c.Create(context.TODO(), resource); err != nil {
			return false, false, fmt.Errorf("failed to create %s %s: %w", gvk.Kind, key, err)
		}
		return true, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("failed to get %s %s: %w", gvk.Kind, key, err)
	}

	if gvk.Group == "apps" && gvk.Kind == "Deployment" {
		if err := checkDeploymentOwner(current, config); err != nil {
			return false, false, err
		}
		if current.GetDeletionTimestamp() != nil {
			return false, false, fmt.Errorf("deployment %s is being deleted", key)
		}
	}

	currentAnnotations := current.GetAnnotations()
	var currentGeneration int64
	if len(currentAnnotations[common.AnnotationKeyConfigurationGeneration]) > 0 {
		currentGeneration, err = strconv.ParseInt(currentAnnotations[common.AnnotationKeyConfigurationGeneration], 10, 64)
		if err != nil {
			return false, false, fmt.Errorf("failed reading current generation for %v: %w", gvk.Kind, err)
		}
	}
	// update if generation bumped, TLS config changed or the rendered manifest changed
	tlsHashChanged := annotations[common.AnnotationKeyTLSConfigHash] !=
		currentAnnotations[common.AnnotationKeyTLSConfigHash]
	renderedHashChanged := renderedHash != currentAnnotations[common.AnnotationKeyRenderedHash]
	if config.Generation <= currentGeneration && !tlsHashChanged && !renderedHashChanged {
		return false, false, nil
	}

	resourceToUpdate := resource
	if gvk.Group == "" && gvk.Kind == "Service" {
		resourceToUpdate, err = serviceForUpdate(resource, current)
		if err != nil {
			return false, false, fmt.Errorf("failed preparing Service update: %w", err)
		}
	}

	// Updating a pre-existing resource must not transfer ownership.
	resourceToUpdate.SetOwnerReferences(current.GetOwnerReferences())
	resourceToUpdate.SetResourceVersion(current.GetResourceVersion())
	if err := c.Update(context.TODO(), resourceToUpdate); err != nil {
		if apierrors.IsConflict(err) {
			return c.ensure(config, gvk, resource)
		}
		return false, false, fmt.Errorf("failed to update %s %s: %w", gvk.Kind, key, err)
	}
	return false, true, nil
}

func checkDeploymentOwner(deployment metav1.Object, config *proxyv1alpha1.ManagedProxyConfiguration) error {
	for _, ref := range deployment.GetOwnerReferences() {
		if ref.UID == config.UID && ref.Kind == "ManagedProxyConfiguration" && ref.Name == config.Name {
			return nil
		}
	}
	return fmt.Errorf("deployment %s/%s is not owned by ManagedProxyConfiguration %s (UID %s)",
		deployment.GetNamespace(), deployment.GetName(), config.Name, config.UID)
}

// serviceForUpdate preserves the network fields assigned by the API server. It mutates a copy so
// that those cluster-specific values do not become part of the rendered hash on a conflict retry.
func serviceForUpdate(resource client.Object, current *unstructured.Unstructured) (client.Object, error) {
	desiredService, ok := resource.DeepCopyObject().(*corev1.Service)
	if !ok {
		return nil, fmt.Errorf("expected *corev1.Service, got %T", resource)
	}

	currentService := &corev1.Service{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(current.Object, currentService); err != nil {
		return nil, err
	}

	desiredService.Spec.ClusterIP = currentService.Spec.ClusterIP
	desiredService.Spec.ClusterIPs = append([]string(nil), currentService.Spec.ClusterIPs...)
	if len(desiredService.Spec.IPFamilies) == 0 {
		desiredService.Spec.IPFamilies = append([]corev1.IPFamily(nil), currentService.Spec.IPFamilies...)
	}
	if desiredService.Spec.IPFamilyPolicy == nil && currentService.Spec.IPFamilyPolicy != nil {
		ipFamilyPolicy := *currentService.Spec.IPFamilyPolicy
		desiredService.Spec.IPFamilyPolicy = &ipFamilyPolicy
	}

	return desiredService, nil
}

// renderedResourceHash hashes a resource's config fields, i.e. all but metadata and status.
func renderedResourceHash(resource client.Object) (string, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(resource)
	if err != nil {
		return "", err
	}
	return addonutils.GetSpecHash(&unstructured.Unstructured{Object: content})
}

func (c *ManagedProxyConfigurationReconciler) ensureEntrypoint(config *proxyv1alpha1.ManagedProxyConfiguration) (string, error) {
	if config.Spec.ProxyServer.Entrypoint.Type == proxyv1alpha1.EntryPointTypeLoadBalancerService {
		proxyService := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   config.Spec.ProxyServer.Namespace,
				Name:        config.Spec.ProxyServer.Entrypoint.LoadBalancerService.Name,
				Annotations: getAnnotation(config.Spec.ProxyServer.Entrypoint.LoadBalancerService.Annotations),
			},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{
					common.LabelKeyComponentName: common.ComponentNameProxyServer,
				},
				Type: corev1.ServiceTypeLoadBalancer,
				Ports: []corev1.ServicePort{
					{
						Name: "proxy-server",
						Port: 8090,
					},
					{
						Name: "agent-server",
						Port: 8091,
					},
				},
			},
		}
		if err := c.Create(context.TODO(), proxyService); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return "", fmt.Errorf("failed to ensure entrypoint service for proxy-server: %w", err)
			}
		}
	}

	switch config.Spec.ProxyServer.Entrypoint.Type {
	case proxyv1alpha1.EntryPointTypeLoadBalancerService:
		namespace := config.Spec.ProxyServer.Namespace
		name := config.Spec.ProxyServer.Entrypoint.LoadBalancerService.Name
		lbSvc, err := c.ServiceGetter.Services(namespace).Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			return "", fmt.Errorf("failed to get service %q/%q: %w", namespace, name, err)
		}
		address := util.LoadBalancerIngressAddress(lbSvc)
		if len(address) == 0 {
			return "", errors.New("external address not yet provisioned")
		}
		return address, nil
	}
	return "", nil
}

func (c *ManagedProxyConfigurationReconciler) ensureBasicResources(ctx context.Context, config *proxyv1alpha1.ManagedProxyConfiguration) error {
	if config.Spec.ProxyServer.Namespace == c.hubNamespace {
		if err := c.protectHubServiceAccount(ctx); err != nil {
			return fmt.Errorf("failed to protect the hub ServiceAccount: %w", err)
		}
	}
	if err := c.ensureNamespace(config); err != nil {
		return err
	}
	return c.ensureSignerSecret(ctx)
}

// Older managers made the Helm-installed account a dependent of a proxy
// configuration. Repair it even when the rendered manifest hasn't changed.
func (c *ManagedProxyConfigurationReconciler) protectHubServiceAccount(ctx context.Context) error {
	accounts := c.nativeClient.CoreV1().ServiceAccounts(c.hubNamespace)
	account, err := accounts.Get(ctx, common.AddonName, metav1.GetOptions{})
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	before := len(account.OwnerReferences)
	account.OwnerReferences = slices.DeleteFunc(account.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return isProxyConfigOwner(&ref) && !ptr.Deref(ref.Controller, false) && ptr.Deref(ref.BlockOwnerDeletion, false)
	})
	if len(account.OwnerReferences) == before {
		return nil
	}
	_, err = accounts.Update(ctx, account, metav1.UpdateOptions{})
	return err
}

func (c *ManagedProxyConfigurationReconciler) ensureSignerSecret(ctx context.Context) error {
	if c.signerSecret.Name == "" {
		return nil
	}
	_, err := c.SecretGetter.Secrets(c.signerSecret.Namespace).Get(ctx, c.signerSecret.Name, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed checking signer secret %s: %w", c.signerSecret, err)
	}

	// All configurations share the manager's signer. Only the current default
	// configuration can own it, regardless of which reconcile noticed the loss.
	owner := &proxyv1alpha1.ManagedProxyConfiguration{}
	if err := c.Get(ctx, client.ObjectKey{Name: common.AddonName}, owner); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !owner.DeletionTimestamp.IsZero() {
		return nil
	}

	// Reuse the in-memory key pair so previously issued certificates stay valid.
	caKeyData, err := x509.MarshalPKCS8PrivateKey(c.SelfSigner.GetSigner())
	if err != nil {
		return fmt.Errorf("failed marshaling the signing CA key: %w", err)
	}
	_, err = selfsigned.DumpCASecret(c.nativeClient, c.signerSecret.Namespace, c.signerSecret.Name,
		c.SelfSigner.CAData(), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: caKeyData}),
		selfsigned.NewOwnerReferenceFromConfig(owner))
	if err != nil {
		return fmt.Errorf("failed restoring signer secret %s: %w", c.signerSecret, err)
	}
	return nil
}

func (c *ManagedProxyConfigurationReconciler) ensureNamespace(config *proxyv1alpha1.ManagedProxyConfiguration) error {
	if err := c.Get(context.TODO(), types.NamespacedName{
		Name: config.Spec.ProxyServer.Namespace,
	}, &corev1.Namespace{}); err != nil {
		if apierrors.IsNotFound(err) {
			if err := c.Create(context.TODO(), &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: config.Spec.ProxyServer.Namespace,
				},
			}); err != nil {
				return fmt.Errorf("failed creating namespace %q on absence: %w", config.Spec.ProxyServer.Namespace, err)
			}
			return nil
		}
		return fmt.Errorf("failed check namespace %q's presence: %w", config.Spec.ProxyServer.Namespace, err)
	}
	return nil
}

func getAnnotation(list []proxyv1alpha1.AnnotationVar) map[string]string {
	if len(list) == 0 {
		return nil
	}
	annotation := make(map[string]string, len(list))
	for _, v := range list {
		if errs := validation.IsQualifiedName(v.Key); len(errs) == 0 {
			klog.Warningf("Annotation key %s validate failed: %s, skip it!", v.Key, strings.Join(errs, ";"))
			continue
		}
		if errs := validation.IsValidLabelValue(v.Value); len(errs) > 0 {
			klog.Warningf("Annotation value %s validate failed: %s, skip it!", v.Key, strings.Join(errs, ";"))
			continue
		}
		annotation[v.Key] = v.Value
	}
	return annotation
}
