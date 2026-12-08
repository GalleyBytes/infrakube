package controllers

import (
	"context"
	"fmt"

	tfv1beta1 "github.com/galleybytes/infrakube/pkg/apis/infrakube/v1"
	"github.com/galleybytes/infrakube/pkg/controlplane/managed"
)

func (r ReconcileTf) publishManagedResourceEvent(ctx context.Context, tf *tfv1beta1.Terraform) {
	if r.ManagedControlPlane == nil {
		return
	}
	_ = r.ManagedControlPlane.PublishResourceEvent(ctx, managed.ResourceEvent{
		Namespace:  tf.Namespace,
		Name:       tf.Name,
		Kind:       "Terraform",
		APIVersion: tf.APIVersion,
		Generation: fmt.Sprint(tf.Generation),
		Phase:      string(tf.Status.Stage.State),
		Message:    tf.Status.Stage.Message,
		Labels:     tf.Labels,
	})
}

func (r ReconcileTf) publishManagedTaskEvent(ctx context.Context, tf *tfv1beta1.Terraform, runOpts TaskOptions, podName, podUID string) {
	if r.ManagedControlPlane == nil {
		return
	}
	_ = r.ManagedControlPlane.PublishTaskEvent(ctx, managed.TaskEvent{
		Namespace:    tf.Namespace,
		ResourceName: tf.Name,
		Generation:   fmt.Sprint(runOpts.generation),
		TaskName:     string(runOpts.task),
		TaskPodUID:   podUID,
		Rerun:        fmt.Sprint(runOpts.generation),
		Phase:        "created",
		Message:      podName,
	})
	if runOpts.requireApproval && (runOpts.task == tfv1beta1.RunPlan || runOpts.task == tfv1beta1.RunPlanDelete) {
		_ = r.ManagedControlPlane.PublishApprovalCheckpoint(ctx, managed.ApprovalCheckpoint{
			Namespace:      tf.Namespace,
			ResourceName:   tf.Name,
			Generation:     fmt.Sprint(runOpts.generation),
			TaskPodName:    podName,
			TaskPodUID:     podUID,
			ApprovalNeeded: true,
			Approved:       false,
			DecisionReason: "awaiting-approval",
		})
	}
}

func (r ReconcileTofu) publishManagedResourceEvent(ctx context.Context, tofu *tfv1beta1.Tofu) {
	if r.ManagedControlPlane == nil {
		return
	}
	_ = r.ManagedControlPlane.PublishResourceEvent(ctx, managed.ResourceEvent{
		Namespace:  tofu.Namespace,
		Name:       tofu.Name,
		Kind:       "Tofu",
		APIVersion: tofu.APIVersion,
		Generation: fmt.Sprint(tofu.Generation),
		Phase:      string(tofu.Status.Stage.State),
		Message:    tofu.Status.Stage.Message,
		Labels:     tofu.Labels,
	})
}

func (r ReconcileTofu) publishManagedTaskEvent(ctx context.Context, tofu *tfv1beta1.Tofu, runOpts TaskOptions, podName, podUID string) {
	if r.ManagedControlPlane == nil {
		return
	}
	_ = r.ManagedControlPlane.PublishTaskEvent(ctx, managed.TaskEvent{
		Namespace:    tofu.Namespace,
		ResourceName: tofu.Name,
		Generation:   fmt.Sprint(runOpts.generation),
		TaskName:     string(runOpts.task),
		TaskPodUID:   podUID,
		Rerun:        fmt.Sprint(runOpts.generation),
		Phase:        "created",
		Message:      podName,
	})
	if runOpts.requireApproval && (runOpts.task == tfv1beta1.RunPlan || runOpts.task == tfv1beta1.RunPlanDelete) {
		_ = r.ManagedControlPlane.PublishApprovalCheckpoint(ctx, managed.ApprovalCheckpoint{
			Namespace:      tofu.Namespace,
			ResourceName:   tofu.Name,
			Generation:     fmt.Sprint(runOpts.generation),
			TaskPodName:    podName,
			TaskPodUID:     podUID,
			ApprovalNeeded: true,
			Approved:       false,
			DecisionReason: "awaiting-approval",
		})
	}
}
