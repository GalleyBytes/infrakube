package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	infrakubev1 "github.com/galleybytes/infrakube/pkg/apis/infrakube/v1"
	controlplanev1alpha1 "github.com/galleybytes/infrakube/pkg/controlplane/proto/v1alpha1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	managedByLabelKey      = "controlplane.infrakube.galleybytes.com/managed-by"
	managedClusterLabelKey = "controlplane.infrakube.galleybytes.com/cluster-name"
	managedResourceOwner   = "stella"
	defaultAPIVersion      = "infrakube.galleybytes.com/v1"
)

func (c *Client) syncDesiredResources(ctx context.Context) error {
	grpcClient, _, ok := c.snapshot()
	if !ok || c.kube == nil {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := grpcClient.ListDesiredResources(callCtx, &controlplanev1alpha1.ListDesiredResourcesRequest{
		AgentId:     c.cfg.AgentID,
		ClusterName: c.cfg.ClusterName,
	})
	if err != nil {
		return err
	}

	desiredKeys := map[string]struct{}{}
	for _, resource := range resp.GetResources() {
		if resource == nil {
			continue
		}
		key := desiredResourceKey(resource.GetKind(), resource.GetNamespace(), resource.GetName())
		desiredKeys[key] = struct{}{}
		if err := c.applyDesiredResource(ctx, resource); err != nil {
			return err
		}
	}
	if err := c.pruneDesiredResources(ctx, desiredKeys); err != nil {
		return err
	}
	return nil
}

func (c *Client) applyDesiredResource(ctx context.Context, resource *controlplanev1alpha1.DesiredResource) error {
	switch resource.GetKind() {
	case "Terraform":
		return c.applyTerraform(ctx, resource)
	case "Tofu":
		return c.applyTofu(ctx, resource)
	default:
		c.log.V(1).Info("skipping unsupported desired resource kind", "kind", resource.GetKind(), "namespace", resource.GetNamespace(), "name", resource.GetName())
		return nil
	}
}

func (c *Client) applyTerraform(ctx context.Context, resource *controlplanev1alpha1.DesiredResource) error {
	spec := infrakubev1.TerraformSpec{}
	if err := json.Unmarshal([]byte(resource.GetSpecJson()), &spec); err != nil {
		return fmt.Errorf("unmarshal Terraform spec for %s/%s: %w", resource.GetNamespace(), resource.GetName(), err)
	}
	current := &infrakubev1.Terraform{}
	key := ctrlclient.ObjectKey{Namespace: resource.GetNamespace(), Name: resource.GetName()}
	if err := c.kube.Get(ctx, key, current); err != nil {
		if !kerrors.IsNotFound(err) {
			return fmt.Errorf("get Terraform %s/%s: %w", resource.GetNamespace(), resource.GetName(), err)
		}
		desired := &infrakubev1.Terraform{
			TypeMeta: metav1.TypeMeta{
				APIVersion: apiVersionOrDefault(resource.GetApiVersion()),
				Kind:       "Terraform",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   resource.GetNamespace(),
				Name:        resource.GetName(),
				Labels:      managedLabels(resource.GetLabels(), c.cfg.ClusterName),
				Annotations: managedAnnotations(resource.GetAnnotations()),
			},
			Spec: spec,
		}
		return c.kube.Create(ctx, desired)
	}
	current.Labels = managedLabels(resource.GetLabels(), c.cfg.ClusterName)
	current.Annotations = managedAnnotations(resource.GetAnnotations())
	current.Spec = spec
	return c.kube.Update(ctx, current)
}

func (c *Client) applyTofu(ctx context.Context, resource *controlplanev1alpha1.DesiredResource) error {
	spec := infrakubev1.TofuSpec{}
	if err := json.Unmarshal([]byte(resource.GetSpecJson()), &spec); err != nil {
		return fmt.Errorf("unmarshal Tofu spec for %s/%s: %w", resource.GetNamespace(), resource.GetName(), err)
	}
	current := &infrakubev1.Tofu{}
	key := ctrlclient.ObjectKey{Namespace: resource.GetNamespace(), Name: resource.GetName()}
	if err := c.kube.Get(ctx, key, current); err != nil {
		if !kerrors.IsNotFound(err) {
			return fmt.Errorf("get Tofu %s/%s: %w", resource.GetNamespace(), resource.GetName(), err)
		}
		desired := &infrakubev1.Tofu{
			TypeMeta: metav1.TypeMeta{
				APIVersion: apiVersionOrDefault(resource.GetApiVersion()),
				Kind:       "Tofu",
			},
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   resource.GetNamespace(),
				Name:        resource.GetName(),
				Labels:      managedLabels(resource.GetLabels(), c.cfg.ClusterName),
				Annotations: managedAnnotations(resource.GetAnnotations()),
			},
			Spec: spec,
		}
		return c.kube.Create(ctx, desired)
	}
	current.Labels = managedLabels(resource.GetLabels(), c.cfg.ClusterName)
	current.Annotations = managedAnnotations(resource.GetAnnotations())
	current.Spec = spec
	return c.kube.Update(ctx, current)
}

func (c *Client) pruneDesiredResources(ctx context.Context, desiredKeys map[string]struct{}) error {
	terraforms := &infrakubev1.TerraformList{}
	if err := c.kube.List(ctx, terraforms, ctrlclient.MatchingLabels{
		managedByLabelKey:      managedResourceOwner,
		managedClusterLabelKey: c.cfg.ClusterName,
	}); err != nil {
		return fmt.Errorf("list managed Terraform resources: %w", err)
	}
	for i := range terraforms.Items {
		item := &terraforms.Items[i]
		if _, ok := desiredKeys[desiredResourceKey("Terraform", item.Namespace, item.Name)]; ok {
			continue
		}
		if err := c.kube.Delete(ctx, item); err != nil && !kerrors.IsNotFound(err) {
			return fmt.Errorf("delete managed Terraform %s/%s: %w", item.Namespace, item.Name, err)
		}
	}

	tofus := &infrakubev1.TofuList{}
	if err := c.kube.List(ctx, tofus, ctrlclient.MatchingLabels{
		managedByLabelKey:      managedResourceOwner,
		managedClusterLabelKey: c.cfg.ClusterName,
	}); err != nil {
		return fmt.Errorf("list managed Tofu resources: %w", err)
	}
	for i := range tofus.Items {
		item := &tofus.Items[i]
		if _, ok := desiredKeys[desiredResourceKey("Tofu", item.Namespace, item.Name)]; ok {
			continue
		}
		if err := c.kube.Delete(ctx, item); err != nil && !kerrors.IsNotFound(err) {
			return fmt.Errorf("delete managed Tofu %s/%s: %w", item.Namespace, item.Name, err)
		}
	}
	return nil
}

func managedLabels(labels map[string]string, clusterName string) map[string]string {
	out := map[string]string{
		managedByLabelKey:      managedResourceOwner,
		managedClusterLabelKey: clusterName,
	}
	for key, value := range labels {
		out[key] = value
	}
	return out
}

func managedAnnotations(annotations map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range annotations {
		out[key] = value
	}
	return out
}

func desiredResourceKey(kind, namespace, name string) string {
	return fmt.Sprintf("%s:%s/%s", kind, namespace, name)
}

func apiVersionOrDefault(value string) string {
	if value == "" {
		return defaultAPIVersion
	}
	return value
}
