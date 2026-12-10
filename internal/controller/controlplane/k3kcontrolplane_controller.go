/*
Copyright 2024.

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

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/rancher/k3k/pkg/controller/kubeconfig"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	upstream "github.com/rancher/k3k/pkg/apis/k3k.io/v1beta1"
	v1 "k8s.io/api/core/v1"
	apiError "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	clusterv1beta2 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capiutil "sigs.k8s.io/cluster-api/util"
	capiKubeconfig "sigs.k8s.io/cluster-api/util/kubeconfig"
	ctrl "sigs.k8s.io/controller-runtime"

	controlplanev1 "github.com/rancher/cluster-api-provider-k3k/api/controlplane/v1beta1"
	infrastructurev1 "github.com/rancher/cluster-api-provider-k3k/api/infrastructure/v1beta1"
	"github.com/rancher/cluster-api-provider-k3k/internal/helm"
)

const (
	ownerNameLabel      = "app.cattle.io/owner-name"
	ownerNamespaceLabel = "app.cattle.io/owner-ns"
	finalizer           = "app.cattle.io/upstream-remove"

	// defaultHTTPSPort is the port of the server URLs that don't specify one.
	defaultHTTPSPort = 443
)

type scope struct {
	logr.Logger

	k3kControlPlane *controlplanev1.K3kControlPlane
	cluster         *clusterv1beta2.Cluster
}

// K3kControlPlaneReconciler reconciles a K3kControlPlane object
type K3kControlPlaneReconciler struct {
	client.Client
	Host client.Client
	Helm *helm.Client
}

// InitReconciler sets up the controller with the Manager.
func InitReconciler(ctx context.Context, mgr ctrl.Manager) error {
	log := ctrl.LoggerFrom(ctx)

	log.Info("Init controlplane Reconciler")

	restClientGetter, err := helm.NewRESTClientGetter(mgr.GetConfig(), mgr.GetRESTMapper())
	if err != nil {
		log.Error(err, "failed to set up REST client getter")
		return err
	}

	helmClient, err := helm.New(ctx, restClientGetter)
	if err != nil {
		log.Error(err, "failed to set up Helm client")
		return err
	}

	// Add k3k repository
	if err := helmClient.AddRepository(ctx, helm.K3kRepoName, helm.K3kRepoURL); err != nil {
		return fmt.Errorf("failed to add k3k repository: %w", err)
	}

	r := &K3kControlPlaneReconciler{
		Client: mgr.GetClient(),
		Helm:   helmClient,
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&controlplanev1.K3kControlPlane{}).
		Complete(r)
}

//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k3kcontrolplanes,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k3kcontrolplanes/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=k3kcontrolplanes/finalizers,verbs=update
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=k3kclusters,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=k3kclusters/status,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status,verbs=get;list;watch;update
//+kubebuilder:rbac:groups=k3k.io,resources=clusters,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=clusterroles,verbs=bind;get;create
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=clusterrolebindings,verbs=get;create
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update
//+kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=namespaces;serviceaccounts,verbs=get;list;watch;create
//+kubebuilder:rbac:groups="",resources=nodes;nodes/proxy,verbs=get;list;watch
//+kubebuilder:rbac:groups="apps",resources=deployments,verbs=get;create
//+kubebuilder:rbac:groups="apps",resources=replicasets,verbs=get;list;watch
//+kubebuilder:rbac:groups="apiextensions.k8s.io",resources=customresourcedefinitions,verbs=get;list;create
//+kubebuilder:rbac:groups=scheduling.k8s.io,resources=priorityclasses,verbs=*

// Reconcile creates a K3k Upstream cluster based on the provided spec of the K3kControlPlane.
func (r *K3kControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	var k3kControlPlane controlplanev1.K3kControlPlane
	if err := r.Get(ctx, req.NamespacedName, &k3kControlPlane); err != nil {
		if apiError.IsNotFound(err) {
			log.Error(err, "couldn't find controlplane")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("unable to get controlplane for request %w", err)
	}

	r.Host = r.Client

	if k3kControlPlane.Spec.HostKubeconfig != nil {
		log.Info("targeting external host cluster")

		hostKubeconfigSecret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      k3kControlPlane.Spec.HostKubeconfig.SecretName,
				Namespace: k3kControlPlane.Spec.HostKubeconfig.SecretNamespace,
			},
		}

		if err := r.Get(ctx, client.ObjectKeyFromObject(hostKubeconfigSecret), hostKubeconfigSecret); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to get host kubeconfig secret: %w", err)
		}

		config, err := clientcmd.RESTConfigFromKubeConfig(hostKubeconfigSecret.Data["value"])
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create RESTConfig from host kubeconfig secret: %w", err)
		}

		hostClient, err := client.New(config, client.Options{Scheme: r.Scheme()})
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create host client: %w", err)
		}

		r.Host = hostClient
	}

	if err := r.ensureK3kController(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("error installing K3k controller: %w", err)
	}

	cluster, err := capiutil.GetOwnerCluster(ctx, r, k3kControlPlane.ObjectMeta)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to get capi cluster owner: %w", err)
	}

	if cluster == nil {
		// capi cluster owner may not be set immediately, but we don't want to process the cluster until it is
		log.Info("CAPI cluster owner not yet set for K3kControlPlane", "controlPlane", k3kControlPlane.Name)

		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	scope := &scope{
		Logger:          log,
		k3kControlPlane: &k3kControlPlane,
		cluster:         cluster,
	}

	if !k3kControlPlane.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, scope)
	}

	return r.reconcileNormal(ctx, scope)
}

func (r *K3kControlPlaneReconciler) reconcileNormal(ctx context.Context, scope *scope) (ctrl.Result, error) {
	upstreamCluster, err := r.reconcileUpstreamCluster(ctx, scope.k3kControlPlane)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to reconcile k3k cluster: %w", err)
	}
	if upstreamCluster == nil {
		return ctrl.Result{}, fmt.Errorf("controlplane wasn't deleting, but we didn't reconcile the cluster")
	}

	scope.Info("Reconciled upstream cluster for controlPlane", "upstreamCluster", upstreamCluster, "controlPlane", scope.k3kControlPlane.Name)

	config, err := r.getKubeconfig(ctx, upstreamCluster)
	if err != nil {
		if apiError.IsNotFound(err) {
			scope.Info("Kubeconfig for upstream cluster not ready yet", "clusterName", upstreamCluster.Name)
			return ctrl.Result{RequeueAfter: time.Second * 5}, nil
		}

		scope.Error(err, "failure getting kubeconfig for cluster", "clusterName", upstreamCluster.Name)

		return ctrl.Result{}, fmt.Errorf("unable to get kubeconfig secret: %w", err)
	}

	if err := r.createKubeconfigSecret(ctx, config, scope.k3kControlPlane); err != nil {
		scope.Error(err, "Unable to store kubeconfig as a secret")
		return ctrl.Result{}, fmt.Errorf("unable to store kubeconfig secret")
	}

	serverURL, err := serverURLFromKubeConfig(config)
	if err != nil {
		scope.Error(err, "Unable to get serverURL from kubeconfig")
		return ctrl.Result{}, fmt.Errorf("unable to resolve server url")
	}

	err = r.updateCluster(ctx, serverURL, scope.cluster)
	if err != nil {
		scope.Error(err, "Unable to update capiCluster")
		return ctrl.Result{}, fmt.Errorf("unable to update capi cluster")
	}

	// Update status if not ready
	statusUpdated := !scope.k3kControlPlane.Status.Ready || !scope.k3kControlPlane.Status.Initialized
	if statusUpdated {
		scope.k3kControlPlane.Status.Ready = true
		scope.k3kControlPlane.Status.Initialized = true
		scope.k3kControlPlane.Status.ExternalManagedControlPlane = true
		scope.k3kControlPlane.Status.ClusterStatus = *upstreamCluster.Status.DeepCopy()

		if err := r.Status().Update(ctx, scope.k3kControlPlane); err != nil {
			scope.Error(err, "unable to update status on controlPlane")
			return ctrl.Result{}, fmt.Errorf("unable to update status")
		}
	}

	if controllerutil.AddFinalizer(scope.k3kControlPlane, finalizer) {
		// the update triggers a new reconciliation
		return ctrl.Result{}, r.Update(ctx, scope.k3kControlPlane)
	}

	return ctrl.Result{}, nil
}

func (r *K3kControlPlaneReconciler) reconcileDelete(ctx context.Context, scope *scope) (ctrl.Result, error) {
	scope.Info("About to remove upstream cluster")
	if err := r.deleteUpstreamClusters(ctx, scope.k3kControlPlane); err != nil {
		scope.Error(err, "Couldn't remove upstream cluster")
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// ensureK3kController
func (r *K3kControlPlaneReconciler) ensureK3kController(ctx context.Context) error {
	log := ctrl.LoggerFrom(ctx)

	var k3kNamespace v1.Namespace
	if err := r.Host.Get(ctx, client.ObjectKey{Name: "k3k-system"}, &k3kNamespace); err != nil {
		if !apiError.IsNotFound(err) {
			return fmt.Errorf("unable to get k3k-system namespace: %w", err)
		}

		log.Error(err, "k3k-system namespace not found: try to install K3k")

		if err := r.Helm.InstallChart(ctx, nil); err != nil {
			return fmt.Errorf("failed to install a K3k release: %w", err)
		}

		log.Info("k3k controller installed successfully")
	}

	log.V(1).Info("k3k-system namespace found, k3k controller should be available")

	return nil
}

// reconcileUpstreamCluster creates/updates the k3k cluster that the k3k controllers will recognize.
// It doesn't remove clusters if the controlPlane is being deleted.
func (r *K3kControlPlaneReconciler) reconcileUpstreamCluster(ctx context.Context, controlPlane *controlplanev1.K3kControlPlane) (*upstream.Cluster, error) {
	log := ctrl.LoggerFrom(ctx)

	clusters, err := r.getUpstreamClusters(ctx, controlPlane)
	if err != nil {
		return nil, fmt.Errorf("failed to get current clusters for controlPlane %s/%s: %w", controlPlane.Namespace, controlPlane.Name, err)
	}

	// Use the embedded upstream ClusterSpec directly
	spec := controlPlane.Spec.ClusterSpec

	if len(clusters) > 1 {
		var names []string
		for i := range clusters {
			names = append(names, clusters[i].Name)
		}
		joinedNames := strings.Join(names, ", ")
		log.Error(fmt.Errorf("controlplane %s owns two or more clusters: %s, refusing to process further", controlPlane.Name, joinedNames), "need to delete upstream clusters")
		if err := r.deleteUpstreamClusters(ctx, controlPlane); err != nil {
			return nil, fmt.Errorf("failed to delete upstream clusters owned by a single controPlane %s: %w", controlPlane.Name, err)
		}
		return nil, fmt.Errorf("reprovisioning needed")
	}

	if len(clusters) == 0 {
		namespace := "k3k-" + controlPlane.Name
		if controlPlane.Spec.HostTargetNamespace != "" {
			namespace = controlPlane.Spec.HostTargetNamespace
		}

		upstreamCluster := upstream.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: controlPlane.Name + "-",
				Namespace:    namespace,
				Labels: map[string]string{
					ownerNameLabel:      controlPlane.Name,
					ownerNamespaceLabel: controlPlane.Namespace,
				},
			},
			Spec: spec,
		}

		virtualClusterNamespace := &v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}

		if err := r.Host.Create(ctx, virtualClusterNamespace); err != nil && !apiError.IsAlreadyExists(err) {
			return nil, fmt.Errorf("unable to create namespace for controlPlane %s: %w", controlPlane.Name, err)
		}

		if err = r.Host.Create(ctx, &upstreamCluster); err != nil {
			return nil, fmt.Errorf("unable to create cluster for controlPlane %s: %w", controlPlane.Name, err)
		}

		return &upstreamCluster, nil
	}
	// at this point we have exactly one cluster
	currentCluster := clusters[0].DeepCopy()
	if reflect.DeepEqual(currentCluster.Spec, spec) {
		return currentCluster, nil
	}
	currentCluster.Spec = spec
	err = r.Host.Update(ctx, currentCluster)
	if err != nil {
		return nil, fmt.Errorf("unable to update cluster for controlPlane %s: %w", controlPlane.Name, err)
	}
	return currentCluster, nil
}

// deleteUpstreamClusters deletes all upstream clusters associated with this controlPlane and removes the finalizer on the controlPlane.
func (r *K3kControlPlaneReconciler) deleteUpstreamClusters(ctx context.Context, controlPlane *controlplanev1.K3kControlPlane) error {
	log := ctrl.LoggerFrom(ctx)

	clusters, err := r.getUpstreamClusters(ctx, controlPlane)
	if err != nil {
		return fmt.Errorf("unable to get current clusters for controlPlane %s/%s: %w", controlPlane.Namespace, controlPlane.Name, err)
	}
	var deleteErrs []error
	for i := range clusters {
		if err := r.Host.Delete(ctx, &clusters[i]); err != nil && !apiError.IsNotFound(err) {
			log.Error(err, "failed to delete upstream cluster "+clusters[i].Name)
			deleteErrs = append(deleteErrs, err)
		}
	}
	if err := errors.Join(deleteErrs...); err != nil {
		return fmt.Errorf("failed to delete some upstream clusters: %w", err)
	}
	controllerutil.RemoveFinalizer(controlPlane, finalizer)
	err = r.Update(ctx, controlPlane)
	if err != nil {
		return fmt.Errorf("unable to update k3k controlplane finalizer after removing clusters: %w", err)
	}
	return nil
}

func (r *K3kControlPlaneReconciler) getUpstreamClusters(ctx context.Context, controlPlane *controlplanev1.K3kControlPlane) ([]upstream.Cluster, error) {
	var currentClusters upstream.ClusterList
	ownerNameRequirement, err := labels.NewRequirement(ownerNameLabel, selection.Equals, []string{controlPlane.Name})
	if err != nil {
		return nil, fmt.Errorf("unable to form label for controlPlane %s: %w", controlPlane.Name, err)
	}
	ownerNamespaceRequirement, err := labels.NewRequirement(ownerNamespaceLabel, selection.Equals, []string{controlPlane.Namespace})
	if err != nil {
		return nil, fmt.Errorf("unable to form label for controlPlane %s: %w", controlPlane.Name, err)
	}
	selector := labels.NewSelector().Add(*ownerNameRequirement).Add(*ownerNamespaceRequirement)
	err = r.Host.List(ctx, &currentClusters, &client.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("unable to list current clusters %w", err)
	}
	return currentClusters.Items, nil
}

// getKubeconfig retrieves the kubeconfig for the given upstream K3k cluster.
func (r *K3kControlPlaneReconciler) getKubeconfig(ctx context.Context, upstreamCluster *upstream.Cluster) (*clientcmdapi.Config, error) {
	// TODO: We set the expiry to one year here, but we need to continually keep this up to date
	cfg := kubeconfig.New()
	cfg.ExpiryDate = time.Hour * 24 * 365

	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to get current config to derive hostname: %w", err)
	}
	u, err := url.Parse(restConfig.Host)
	if err != nil {
		return nil, fmt.Errorf("unable to extract URL from specificed hostname: %s, %w", restConfig.Host, err)
	}

	return cfg.Generate(ctx, r.Host, upstreamCluster, u.Hostname())
}

// createKubeconfigSecret stores the kubeconfig into a secret which can be retrieved by CAPI later on
func (r *K3kControlPlaneReconciler) createKubeconfigSecret(ctx context.Context, kubeConfig *clientcmdapi.Config, controlPlane *controlplanev1.K3kControlPlane) error {
	ownerRef := controlPlaneOwnerRef(controlPlane)
	kubeConfigData, err := clientcmd.Write(*kubeConfig)
	if err != nil {
		return fmt.Errorf("unable to marshall kubeconfig %w", err)
	}
	secret := capiKubeconfig.GenerateSecretWithOwner(client.ObjectKeyFromObject(controlPlane), kubeConfigData, ownerRef)
	err = r.Create(ctx, secret)
	if apiError.IsAlreadyExists(err) {
		var currentSecret v1.Secret
		if err := r.Get(ctx, client.ObjectKeyFromObject(secret), &currentSecret); err != nil {
			return fmt.Errorf("detected conflict in secret %s, but was unable to get the secret: %w", secret.Name, err)
		}
		// TODO: We probably should correct the capi label here as well
		currentSecret = *currentSecret.DeepCopy()
		currentSecret.Data = secret.Data
		if err := r.Update(ctx, &currentSecret); err != nil {
			return fmt.Errorf("unable to update secret %s: %w", secret.Name, err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("unable to create secret %s with non-conflict error: %w", secret.Name, err)
	}
	return nil
}

func (r *K3kControlPlaneReconciler) updateCluster(ctx context.Context, serverURL *url.URL, capiCluster *clusterv1beta2.Cluster) error {
	clusterRef := capiCluster.Spec.InfrastructureRef
	if clusterRef.Kind != "K3kCluster" {
		return fmt.Errorf("unable to update cluster, infrastructure is not for a k3k cluster %v", clusterRef)
	}
	k3kObjectKey := client.ObjectKey{
		Name:      clusterRef.Name,
		Namespace: capiCluster.Namespace,
	}

	var k3kCluster infrastructurev1.K3kCluster
	if err := r.Get(ctx, k3kObjectKey, &k3kCluster); err != nil {
		return fmt.Errorf("unable to get k3k cluster %s/%s: %w", k3kObjectKey.Namespace, k3kObjectKey.Name, err)
	}

	host, port, err := endpointFromURL(serverURL)
	if err != nil {
		return err
	}

	k3kCluster = *k3kCluster.DeepCopy()
	k3kCluster.Spec.ControlPlaneEndpoint.Host = host
	k3kCluster.Spec.ControlPlaneEndpoint.Port = port

	if err := r.Update(ctx, &k3kCluster); err != nil {
		return fmt.Errorf("unable to update k3kCluster %s with host and port: %w", k3kCluster.Name, err)
	}

	k3kCluster.Status = infrastructurev1.K3kClusterStatus{}
	k3kCluster.Status.Ready = true

	if err := r.Status().Update(ctx, &k3kCluster); err != nil {
		return fmt.Errorf("unable to update k3kCluster %s status: %w", k3kCluster.Name, err)
	}

	// Update the CAPI Cluster's control plane endpoint
	capiCluster = capiCluster.DeepCopy()
	capiCluster.Spec.ControlPlaneEndpoint.Host = host
	capiCluster.Spec.ControlPlaneEndpoint.Port = k3kCluster.Spec.ControlPlaneEndpoint.Port

	if err := r.Update(ctx, capiCluster); err != nil {
		return fmt.Errorf("unable to update CAPI cluster %s with control plane endpoint: %w", capiCluster.Name, err)
	}

	capiCluster.Status.Initialization.ControlPlaneInitialized = ptr.To(true)
	capiCluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)

	if err := r.Status().Update(ctx, capiCluster); err != nil {
		return fmt.Errorf("unable to update CAPI cluster %s with control plane endpoint: %w", capiCluster.Name, err)
	}

	return nil
}

func serverURLFromKubeConfig(config *clientcmdapi.Config) (*url.URL, error) {
	ctx, ok := config.Contexts[config.CurrentContext]
	if !ok {
		return nil, fmt.Errorf("current context %s was not a valid context", config.CurrentContext)
	}
	cluster, ok := config.Clusters[ctx.Cluster]
	if !ok {
		return nil, fmt.Errorf("cluster %s defined in context %s was not a valid cluster", ctx.Cluster, config.CurrentContext)
	}
	serverURL, err := url.Parse(cluster.Server)
	if err != nil {
		return nil, fmt.Errorf("unable to parse server url %s into a url", serverURL)
	}
	if serverURL == nil {
		return nil, fmt.Errorf("serverURL was parsed, but was nil")
	}
	return serverURL, nil
}

// endpointFromURL returns the host and the port of the API server of the virtual cluster.
// K3k leaves the port out of the URL when it's the default HTTPS one, but CAPI needs it to consider the endpoint valid.
func endpointFromURL(serverURL *url.URL) (string, int32, error) {
	port := serverURL.Port()
	if port == "" {
		return serverURL.Hostname(), defaultHTTPSPort, nil
	}

	intPort, err := strconv.ParseInt(port, 10, 32)
	if err != nil {
		return "", 0, fmt.Errorf("unable to cast port %s from string to int: %w", port, err)
	}

	return serverURL.Hostname(), int32(intPort), nil
}

func controlPlaneOwnerRef(controlPlane *controlplanev1.K3kControlPlane) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: controlPlane.APIVersion,
		Kind:       controlPlane.Kind,
		Name:       controlPlane.Name,
		UID:        controlPlane.UID,
	}
}
