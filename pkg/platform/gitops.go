package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

var StackResource = schema.GroupVersionResource{Group: "platform.infrakube.io", Version: "v1alpha1", Resource: "stacks"}

type GitOps struct {
	Store  *Store
	Config ExecutionConfig
	Kube   dynamic.Interface
}

func (g *GitOps) Loop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := g.Tick(ctx); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("stack manifest reconciliation failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g *GitOps) Tick(ctx context.Context) error {
	for namespace := range g.Config.Tenants {
		list, err := g.Kube.Resource(StackResource).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if err := g.sync(ctx, obj); err != nil {
				g.status(ctx, obj, "Blocked", err.Error(), 0)
				slog.Error("stack manifest rejected", "namespace", namespace, "name", obj.GetName(), "error", err)
			}
		}
	}
	return nil
}

func (g *GitOps) desiredStack(obj *unstructured.Unstructured) (Stack, error) {
	get := func(key string) string {
		value, _, _ := unstructured.NestedString(obj.Object, "spec", key)
		return value
	}
	inputs, _, err := unstructured.NestedStringMap(obj.Object, "spec", "inputs")
	if err != nil {
		return Stack{}, errors.New("inputs must be a string map")
	}
	stack := Stack{ID: obj.GetName(), Name: obj.GetName(), Namespace: obj.GetNamespace(),
		Team: get("team"), Environment: get("environment"), Account: get("account"), Region: get("region"),
		Engine: get("engine"), Module: get("module"), Release: get("release"), Inputs: inputs, Ownership: "git"}
	if raw, found, err := unstructured.NestedMap(obj.Object, "spec", "secretInputs"); err != nil {
		return Stack{}, errors.New("secretInputs must contain namespace-local name/key references")
	} else if found {
		body, err := json.Marshal(raw)
		if err != nil {
			return Stack{}, err
		}
		if err := json.Unmarshal(body, &stack.SecretInputs); err != nil {
			return Stack{}, errors.New("invalid secretInputs references")
		}
	}
	if err := g.Config.ValidateStack(stack); err != nil {
		return Stack{}, err
	}
	return stack, nil
}

func (g *GitOps) sync(ctx context.Context, obj *unstructured.Unstructured) error {
	if obj.GetDeletionTimestamp() != nil {
		// Deletion never calls an engine, removes state or destroys a resource.
		return nil
	}
	stack, err := g.desiredStack(obj)
	if err != nil {
		return err
	}
	old, err := g.Store.Stack(ctx, stack.ID)
	changed := errors.Is(err, ErrNotFound)
	if err != nil && !changed {
		return err
	}
	if !changed {
		if old.Ownership != "git" {
			return errors.New("stack is API-owned; explicit ownership handoff required")
		}
		identity, err := g.Store.ArtifactIdentity(ctx, stack.ID)
		if err != nil {
			return err
		}
		if identity != string(obj.GetUID()) {
			return errors.New("manifest identity changed; explicit adoption is required before reusing existing state")
		}
		candidate := old
		candidate.Inputs, candidate.Module, candidate.Release = stack.Inputs, stack.Module, stack.Release
		candidate.SecretInputs = stack.SecretInputs
		candidate.Environment, candidate.Account, candidate.Region = stack.Environment, stack.Account, stack.Region
		candidate.Team, candidate.Namespace, candidate.Engine = stack.Team, stack.Namespace, stack.Engine
		changed = !reflect.DeepEqual(old, candidate)
		stack = candidate
	}
	if changed {
		stack, err = g.Store.PutStack(ctx, stack, ManifestRequester)
		if err != nil {
			return err
		}
		if err := g.Store.SaveArtifactIdentity(ctx, stack.ID, string(obj.GetUID())); err != nil {
			return err
		}
		fingerprint, err := g.Config.ContextDigest(stack)
		if err != nil {
			return err
		}
		if _, err := g.Store.CreateRun(ctx, stack.ID, "plan", ManifestRequester, fingerprint); err != nil && !errors.Is(err, ErrConflict) {
			return err
		}
		stack, err = g.Store.Stack(ctx, stack.ID)
		if err != nil {
			return err
		}
	}
	observed := int64(0)
	if stack.Status == "Succeeded" && stack.ObservedGeneration == stack.Generation {
		observed = obj.GetGeneration()
	}
	if err := g.status(ctx, obj, stack.Status, "Latest run: "+stack.LatestRun, observed); err != nil {
		return err
	}
	interval, _, _ := unstructured.NestedInt64(obj.Object, "spec", "driftIntervalSeconds")
	if interval >= 60 && interval <= 86400 && terminal(stack.Status) && time.Since(stack.UpdatedAt) > time.Duration(interval)*time.Second {
		fingerprint, err := g.Config.ContextDigest(stack)
		if err != nil {
			return err
		}
		_, err = g.Store.CreateRun(ctx, stack.ID, "drift", "drift-scheduler", fingerprint)
		if !errors.Is(err, ErrConflict) {
			return err
		}
	}
	return nil
}

// Manifest returns a safe projection of the current desired object, not its
// last observed metadata snapshot, annotations or secret material.
func (g *GitOps) Manifest(ctx context.Context, stack Stack) (SourceManifest, error) {
	obj, err := g.Kube.Resource(StackResource).Namespace(stack.Namespace).Get(ctx, stack.Name, metav1.GetOptions{})
	if err != nil {
		return SourceManifest{}, err
	}
	identity, err := g.Store.ArtifactIdentity(ctx, stack.ID)
	if err != nil {
		return SourceManifest{}, err
	}
	if identity == "" || identity != string(obj.GetUID()) || obj.GetDeletionTimestamp() != nil {
		return SourceManifest{}, fmtConflict("manifest identity changed or is being deleted")
	}
	desired, err := g.desiredStack(obj)
	if err != nil {
		return SourceManifest{}, err
	}
	if desired.ID != stack.ID || desired.Namespace != stack.Namespace || desired.Team != stack.Team || desired.Engine != stack.Engine {
		return SourceManifest{}, fmtConflict("manifest targets a different immutable stack context")
	}
	spec := map[string]any{
		"team": desired.Team, "environment": desired.Environment, "account": desired.Account, "region": desired.Region,
		"engine": desired.Engine, "module": desired.Module, "release": desired.Release, "inputs": desired.Inputs,
	}
	if len(desired.SecretInputs) > 0 {
		spec["secretInputs"] = desired.SecretInputs
	}
	if interval, found, err := unstructured.NestedInt64(obj.Object, "spec", "driftIntervalSeconds"); err != nil {
		return SourceManifest{}, err
	} else if found {
		if interval < 60 || interval > 86400 {
			return SourceManifest{}, errors.New("manifest drift interval is outside the supported range")
		}
		spec["driftIntervalSeconds"] = interval
	}
	body, err := yaml.Marshal(map[string]any{
		"apiVersion": StackResource.Group + "/" + StackResource.Version, "kind": "Stack",
		"metadata": map[string]string{"name": desired.Name, "namespace": desired.Namespace}, "spec": spec,
	})
	if err != nil {
		return SourceManifest{}, err
	}
	return SourceManifest{Language: "yaml", Content: string(body)}, nil
}

func (g *GitOps) status(ctx context.Context, obj *unstructured.Unstructured, phase, message string, observed int64) error {
	ready := "False"
	if phase == "Succeeded" && observed == obj.GetGeneration() {
		ready = "True"
	}
	status := map[string]any{
		"phase": phase, "observedGeneration": observed, "message": message,
		"conditions": []any{map[string]any{
			"type": "Ready", "status": ready, "reason": phase, "message": message,
			"observedGeneration": observed,
		}},
	}
	current, _, _ := unstructured.NestedMap(obj.Object, "status")
	if reflect.DeepEqual(current, status) {
		return nil
	}
	copy := obj.DeepCopy()
	if err := unstructured.SetNestedMap(copy.Object, status, "status"); err != nil {
		return err
	}
	_, err := g.Kube.Resource(StackResource).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{})
	return err
}

func (s *Store) SaveArtifactIdentity(ctx context.Context, id, uid string) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO platform_manifest_identity(stack_id,uid) VALUES($1,$2)
 ON CONFLICT(stack_id) DO NOTHING`, id, uid)
	if err != nil {
		return err
	}
	if rows, err := result.RowsAffected(); err != nil {
		return err
	} else if rows == 0 {
		old, err := s.ArtifactIdentity(ctx, id)
		if err != nil {
			return err
		}
		if old != uid {
			return errors.New("manifest identity cannot be replaced implicitly")
		}
	}
	return nil
}

func (s *Store) ArtifactIdentity(ctx context.Context, id string) (string, error) {
	var uid string
	if err := s.db.QueryRowContext(ctx, `SELECT uid FROM platform_manifest_identity WHERE stack_id=$1`, id).Scan(&uid); err != nil {
		return "", fmt.Errorf("read manifest identity: %w", err)
	}
	return uid, nil
}

func safeEvidence(stack Stack, run *Run) json.RawMessage {
	// Input values, raw state, raw logs and raw plan JSON never cross the AI boundary.
	body, _ := json.Marshal(struct {
		Stack map[string]any `json:"stack"`
		Run   *Run           `json:"run,omitempty"`
	}{
		Stack: map[string]any{"name": stack.Name, "team": stack.Team, "environment": stack.Environment,
			"engine": stack.Engine, "module": stack.Module, "release": stack.Release,
			"generation": stack.Generation, "status": stack.Status},
		Run: run,
	})
	return body
}
