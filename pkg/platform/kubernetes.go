package platform

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type Scheduler struct {
	Store               *Store
	Config              ExecutionConfig
	Kube                kubernetes.Interface
	PolicyDigest        string
	CurrentPolicyDigest func(context.Context, string) (string, error)
}

func boolPtr(v bool) *bool    { return &v }
func int32Ptr(v int32) *int32 { return &v }
func int64Ptr(v int64) *int64 { return &v }

func (s *Scheduler) Job(run Run, phase string, stack Stack) *batchv1.Job {
	name := "ik-" + run.ID + "-" + phase
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: stack.Namespace, Labels: map[string]string{
			"app.kubernetes.io/name": "infrakube-worker", "infrakube.io/stack": stack.ID, "infrakube.io/run": run.ID,
		}},
		Spec: batchv1.JobSpec{
			BackoffLimit: int32Ptr(0), ActiveDeadlineSeconds: int64Ptr(int64(s.Config.TimeoutSeconds + 30)),
			TTLSecondsAfterFinished: int32Ptr(86400),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": "infrakube-worker", "infrakube.io/stack": stack.ID, "infrakube.io/run": run.ID}},
				Spec: corev1.PodSpec{
					ServiceAccountName: s.Config.ServiceAccount,
					NodeSelector:       s.Config.NodeSelector,
					RestartPolicy:      corev1.RestartPolicyNever,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: boolPtr(true), RunAsUser: int64Ptr(65532), RunAsGroup: int64Ptr(65532), FSGroup: int64Ptr(65532),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name: "worker", Image: s.Config.Image, ImagePullPolicy: corev1.PullIfNotPresent,
						Command: []string{"/usr/local/bin/infrakube-platform"},
						Args:    []string{"worker", "--config=/etc/infrakube/config.json", "--run=" + run.ID, "--phase=" + phase},
						EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: s.Config.Secret}}}},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: boolPtr(false), ReadOnlyRootFilesystem: boolPtr(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "state", MountPath: s.Config.DataDirectory},
							{Name: "config", MountPath: "/etc/infrakube", ReadOnly: true},
							{Name: "catalog", MountPath: "/catalog", ReadOnly: true},
							{Name: "tmp", MountPath: "/tmp"},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "state", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: s.Config.VolumeClaim}}},
						{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: s.Config.ConfigMap}}}},
						{Name: "catalog", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "infrakube-catalog"}}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: resource.NewQuantity(64<<20, resource.BinarySI)}}},
					},
				},
			},
		},
	}
}

func (s *Scheduler) Loop(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.Tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("scheduler reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Scheduler) Tick(ctx context.Context) error {
	connection, err := s.Store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer connection.Close()
	var leader bool
	if err := connection.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(76103422)`).Scan(&leader); err != nil {
		return err
	}
	if !leader {
		return nil
	}
	defer connection.ExecContext(context.Background(), `SELECT pg_advisory_unlock(76103422)`)
	runs, err := s.Store.ActiveRuns(ctx)
	if err != nil {
		return err
	}
	active := 0
	for _, run := range runs {
		if run.Status == "Planning" || run.Status == "Applying" || run.Status == "Reconciling" {
			active++
		}
	}
	for _, run := range runs {
		if terminal(run.Status) || run.Status == "Blocked" {
			continue
		}
		stack, err := s.Store.Stack(ctx, run.StackID)
		if err != nil {
			return err
		}
		if run.Status == "AwaitingApproval" {
			policyDigest := s.PolicyDigest
			if s.CurrentPolicyDigest != nil {
				policyDigest, err = s.CurrentPolicyDigest(ctx, stack.Module)
				if err != nil {
					return fmt.Errorf("current module plan policy unavailable: %w", err)
				}
			}
			fingerprint, err := s.Config.ContextDigest(stack)
			if err != nil {
				return err
			}
			if fingerprint != run.ContextDigest || (policyDigest != "" && policyDigest != run.PolicyDigest) ||
				run.ApprovalExpires == nil || time.Now().After(*run.ApprovalExpires) {
				_, err := s.Store.UpdateRun(ctx, run.ID, "scheduler", "run.review-invalidated", func(current *Run, _ *Stack) error {
					if current.Status != "AwaitingApproval" {
						return ErrConflict
					}
					current.Status, current.Reason = "Stale", "approval expired or source, policy or desired configuration changed"
					return nil
				})
				if err != nil && !errors.Is(err, ErrConflict) {
					return err
				}
			}
			continue
		}
		phase := "plan"
		if run.Status == "Approved" || run.Status == "Applying" {
			phase = "apply"
		} else if run.Status == "Reconciling" {
			phase = "recover"
		}
		if run.Status == "Queued" || run.Status == "Approved" {
			if active >= s.Config.MaxConcurrentRuns {
				continue
			}
			from := run.Status
			run, err = s.Store.UpdateRun(ctx, run.ID, "scheduler", "run.dispatch", func(r *Run, current *Stack) error {
				if r.Status != from {
					return ErrConflict
				}
				if r.Generation != current.Generation {
					r.Status, r.Reason = "Stale", "desired generation changed before execution"
					return nil
				}
				r.Status = "Planning"
				if phase == "apply" {
					if r.ApprovalExpires == nil || time.Now().After(*r.ApprovalExpires) {
						r.Status, r.Reason = "Stale", "approval expired before execution"
						return nil
					}
					r.Status = "Applying"
				}
				r.WorkerClaim = ""
				r.JobName = s.Job(*r, phase, *current).Name
				return nil
			})
			if errors.Is(err, ErrConflict) {
				continue
			}
			if err != nil {
				return err
			}
			if terminal(run.Status) {
				continue
			}
			active++
		}
		job := s.Job(run, phase, stack)
		current, err := s.Kube.BatchV1().Jobs(stack.Namespace).Get(ctx, job.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			// A persisted worker claim is a fence against replay after Pod/Job loss.
			if run.WorkerClaim != "" {
				if err := s.interrupted(ctx, run, "worker Job disappeared after execution began"); err != nil {
					return err
				}
				continue
			}
			_, err = s.Kube.BatchV1().Jobs(stack.Namespace).Create(ctx, job, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("create isolated worker job: %w", err)
			}
			continue
		}
		if err != nil {
			return err
		}
		done := current.Status.Succeeded > 0 || current.Status.Failed > 0
		for _, condition := range current.Status.Conditions {
			done = done || ((condition.Type == batchv1.JobFailed || condition.Type == batchv1.JobComplete) && condition.Status == corev1.ConditionTrue)
		}
		if done && time.Since(run.UpdatedAt) > 5*time.Second {
			fresh, err := s.Store.Run(ctx, run.ID)
			if err != nil {
				return err
			}
			if fresh.Status == run.Status {
				if err := s.interrupted(ctx, fresh, "worker stopped without recording a verified outcome"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *Scheduler) interrupted(ctx context.Context, run Run, reason string) error {
	_, err := s.Store.UpdateRun(ctx, run.ID, "scheduler", "run.interrupted", func(r *Run, _ *Stack) error {
		if r.Status != run.Status {
			return ErrConflict
		}
		r.Status = "Failed"
		if run.Status == "Applying" || run.Status == "Reconciling" {
			r.Status = "Blocked"
		}
		r.Reason = reason + "; no automatic apply retry"
		return nil
	})
	return err
}
