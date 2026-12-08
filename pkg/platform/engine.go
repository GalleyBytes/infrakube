package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type PolicyResult struct {
	Allowed  bool
	Digest   string
	Findings []string
}

type PolicyCheck func(context.Context, Stack, json.RawMessage) (PolicyResult, error)

type Executor struct {
	Store         *Store
	Config        ExecutionConfig
	Policy        PolicyCheck
	ResolveSecret func(context.Context, string, SecretKeyReference) (string, string, error)
	// AuthorizeApproval rechecks the sealed identity against current authority
	// configuration and bindings. A nil callback always denies apply.
	AuthorizeApproval func(ApprovalGrant, Run, Stack) error
}

type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errors.New("engine output exceeded configured size limit")
	}
	return b.Buffer.Write(p)
}

func (e *Executor) command(ctx context.Context, stack Stack, dir string, args ...string) ([]byte, error) {
	if _, err := e.Store.UpdateRun(ctx, stack.LatestRun, "worker", "engine."+args[0]+".started", func(_ *Run, _ *Stack) error { return nil }); err != nil {
		return nil, fmt.Errorf("required execution audit unavailable: %w", err)
	}
	path := e.Config.EnginePaths[stack.Engine]
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Cancel = func() error {
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "TF_IN_AUTOMATION=1",
		"TF_INPUT=0", "CHECKPOINT_DISABLE=1",
	}
	for _, key := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR", "KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT", "KUBERNETES_SERVICE_PORT_HTTPS",
		"AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_REGION", "AWS_DEFAULT_REGION", "AWS_STS_REGIONAL_ENDPOINTS", "AWS_USE_FIPS_ENDPOINT",
		"GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_PROJECT", "AZURE_CLIENT_ID", "AZURE_TENANT_ID", "AZURE_FEDERATED_TOKEN_FILE"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	var stdout, stderr cappedBuffer
	stdout.limit, stderr.limit = 8<<20, 2<<20
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// Provider stdout/stderr can contain arbitrary secrets. Do not copy it to
		// the public run reason or Pod logs.
		raw := append(append([]byte{}, stdout.Bytes()...), stderr.Bytes()...)
		if saveErr := e.Store.SaveArtifact(persistCtx, stack.LatestRun, "diagnostic-"+newID("stage"), raw); saveErr != nil {
			return nil, fmt.Errorf("engine failed and encrypted diagnostics could not be retained: %w", saveErr)
		}
		if _, saveErr := e.Store.UpdateRun(persistCtx, stack.LatestRun, "worker", "engine.failure-classified", func(run *Run, _ *Stack) error {
			run.FailureCategory = classifyEngineFailure(raw)
			if errors.Is(ctx.Err(), context.Canceled) {
				run.FailureCategory = "execution-interrupted"
			} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				run.FailureCategory = "execution-timeout"
			}
			return nil
		}); saveErr != nil {
			return nil, fmt.Errorf("engine failed and safe failure category could not be retained: %w", saveErr)
		}
		return nil, fmt.Errorf("%s %s failed; restricted encrypted diagnostics retained", stack.Engine, args[0])
	}
	if _, err := e.Store.UpdateRun(ctx, stack.LatestRun, "worker", "engine."+args[0]+".completed", func(_ *Run, _ *Stack) error { return nil }); err != nil {
		return nil, fmt.Errorf("required completion audit unavailable: %w", err)
	}
	return stdout.Bytes(), nil
}

func classifyEngineFailure(raw []byte) string {
	text := strings.ToLower(string(raw))
	for _, signature := range []struct{ match, category string }{
		{"error acquiring the state lock", "state-lock-held"},
		{"accessdenied", "authorization-denied"},
		{"forbidden", "authorization-denied"},
		{"invalidclienttokenid", "invalid-cloud-identity"},
		{"no valid credential sources", "missing-cloud-identity"},
		{"failed to query available provider packages", "provider-registry-unavailable"},
		{"inconsistent dependency lock file", "provider-lock-mismatch"},
		{"saved plan is stale", "native-state-changed"},
		{"timeout while waiting", "resource-readiness-timeout"},
		{"invalid value for variable", "input-validation-failed"},
	} {
		if strings.Contains(text, signature.match) {
			return signature.category
		}
	}
	return "engine-command-failed"
}

func (e *Executor) workspace(stack Stack) (string, error) {
	if !safeName.MatchString(stack.ID) {
		return "", errors.New("invalid stack workspace")
	}
	dir := filepath.Join(e.Config.DataDirectory, "stacks", stack.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	return dir, nil
}

func (e *Executor) prepare(ctx context.Context, stack Stack, phase, expectedContext string, resolvedSecrets map[string]string) (string, error) {
	dir, err := e.workspace(stack)
	if err != nil {
		return "", err
	}
	module := e.Config.Modules[stack.Module]
	files, err := moduleFiles(module.Directory, module.lockFile(stack.Engine))
	if err != nil {
		return "", err
	}
	existing, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, file := range existing {
		if !file.IsDir() && (strings.HasSuffix(file.Name(), ".tf") || file.Name() == ".terraform.lock.hcl") {
			if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
				return "", err
			}
		}
	}
	for _, file := range files {
		source, err := os.Open(file.path)
		if err != nil {
			return "", err
		}
		dest, err := os.OpenFile(filepath.Join(dir, file.name), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err == nil {
			_, err = io.Copy(dest, source)
			if closeErr := dest.Close(); err == nil {
				err = closeErr
			}
		}
		source.Close()
		if err != nil {
			return "", err
		}
	}
	prepared := e.Config
	localModule := module
	localModule.Directory = dir
	localModule.LockFiles = nil
	prepared.Modules = map[string]CatalogModule{stack.Module: localModule}
	actualContext, err := prepared.ContextDigest(stack)
	if err != nil || actualContext != expectedContext {
		return "", errors.New("prepared module differs from the reviewed execution context")
	}
	inputs := make(map[string]string, len(module.Inputs))
	for key, value := range module.Inputs {
		inputs[key] = value
	}
	for key, value := range stack.Inputs {
		inputs[key] = value
	}
	fingerprints := make(map[string]string, len(stack.SecretInputs))
	for variable, reference := range stack.SecretInputs {
		if e.ResolveSecret == nil {
			return "", errors.New("secret resolution is not configured")
		}
		value, fingerprint, err := e.ResolveSecret(ctx, stack.Namespace, reference)
		if err != nil {
			return "", fmt.Errorf("required namespace-local secret %s is unavailable", reference.Name)
		}
		inputs[variable], fingerprints[variable] = value, fingerprint
		resolvedSecrets[variable] = value
	}
	secretContext, err := json.Marshal(fingerprints)
	if err != nil {
		return "", err
	}
	if phase == "plan" {
		if err := e.Store.SaveArtifact(ctx, stack.LatestRun, "secret-bindings", secretContext); err != nil {
			return "", err
		}
	} else {
		approved, err := e.Store.Artifact(ctx, stack.LatestRun, "secret-bindings")
		if err != nil || !bytes.Equal(approved, secretContext) {
			return "", errors.New("secret identity or version changed; a fresh plan is required")
		}
	}
	for key, value := range map[string]string{"stack_name": stack.ID, "namespace": stack.Namespace, "team": stack.Team, "environment": stack.Environment,
		"account": stack.Account, "region": stack.Region} {
		if _, ok := module.Inputs[key]; ok {
			inputs[key] = value
		}
	}
	// Scope is assigned by the trusted catalog, never user-controlled tfvars.
	body, err := json.Marshal(inputs)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "infrakube.auto.tfvars.json"), body, 0600); err != nil {
		return "", err
	}
	version, err := e.command(ctx, stack, dir, "version", "-json")
	if err != nil {
		return "", err
	}
	var v struct {
		Version string `json:"terraform_version"`
	}
	if err := json.Unmarshal(version, &v); err != nil || v.Version != e.Config.EngineVersions[stack.Engine] {
		return "", errors.New("engine version does not match administrator-pinned version")
	}
	if _, err := os.Stat(filepath.Join(dir, ".terraform.lock.hcl")); err != nil {
		return "", errors.New("approved module is missing its provider lock file")
	}
	if _, err := e.command(ctx, stack, dir, "init", "-input=false", "-lockfile=readonly", "-no-color"); err != nil {
		return "", err
	}
	return dir, nil
}

func (e *Executor) Execute(ctx context.Context, runID, phase string) (resultErr error) {
	if phase != "plan" && phase != "apply" && phase != "recover" {
		return errors.New("unsupported execution phase")
	}
	ctx, cancel := context.WithTimeout(ctx, e.Config.Timeout())
	defer cancel()
	run, err := e.Store.Run(ctx, runID)
	if err != nil {
		return err
	}
	stack, err := e.Store.Stack(ctx, run.StackID)
	if err != nil {
		return err
	}
	stack.LatestRun = run.ID
	if err := e.Config.ValidateStack(stack); err != nil {
		return err
	}
	if expectedRole := e.Config.WorkerDatabaseRoles[stack.Namespace]; expectedRole != "" {
		var role string
		if err := e.Store.db.QueryRowContext(ctx, "SELECT current_user").Scan(&role); err != nil {
			return err
		}
		if role != expectedRole {
			return errors.New("worker database identity is not the configured namespace-scoped role")
		}
	}
	contextDigest, err := e.Config.ContextDigest(stack)
	if err != nil {
		return err
	}
	expected := "Planning"
	if phase == "apply" {
		expected = "Applying"
	} else if phase == "recover" {
		expected = "Reconciling"
	}
	if run.Status != expected {
		return fmt.Errorf("worker does not own expected run phase %s", expected)
	}
	run, err = e.Store.UpdateRun(ctx, runID, "worker", "worker.claim", func(r *Run, _ *Stack) error {
		if r.Status != expected || r.WorkerClaim != "" {
			return fmt.Errorf("%w: execution phase already claimed; refusing process replay", ErrConflict)
		}
		r.WorkerClaim = newID(phase)
		return nil
	})
	if err != nil {
		return err
	}
	connection, err := e.Store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer connection.Close()
	var locked bool
	if err := connection.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 1))`, stack.ID).Scan(&locked); err != nil || !locked {
		return errors.New("exclusive state execution ownership unavailable")
	}
	defer connection.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtextextended($1, 1))`, stack.ID)
	if phase != "recover" && (run.Generation != stack.Generation || run.ContextDigest != contextDigest) {
		_, err := e.Store.UpdateRun(ctx, runID, "worker", "run.stale", func(r *Run, _ *Stack) error {
			r.Status, r.Reason = "Stale", "configuration or approved module changed; request a fresh plan"
			return nil
		})
		return err
	}
	defer func() {
		if resultErr == nil {
			return
		}
		// A timeout during apply does not prove a remote operation stopped.
		updateCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_, updateErr := e.Store.UpdateRun(updateCtx, runID, "worker", "run.error", func(r *Run, _ *Stack) error {
			if r.Status != expected {
				return ErrConflict
			}
			r.Status = "Failed"
			if phase == "apply" || phase == "recover" {
				r.Status = "Blocked"
			}
			r.Reason = resultErr.Error()
			return nil
		})
		if updateErr != nil {
			resultErr = fmt.Errorf("%w; recording failure: %v", resultErr, updateErr)
		}
	}()
	if phase == "apply" {
		if err := e.authorizeApproval(ctx, run, stack); err != nil {
			return err
		}
	}
	workspace, err := e.workspace(stack)
	if err != nil {
		return err
	}
	defer os.Remove(filepath.Join(workspace, "infrakube.auto.tfvars.json"))
	resolvedSecrets := map[string]string{}
	dir, err := e.prepare(ctx, stack, phase, contextDigest, resolvedSecrets)
	if err != nil {
		return err
	}
	if phase == "apply" {
		return e.apply(ctx, run, stack, dir)
	}
	if phase == "recover" {
		return e.recover(ctx, run, stack, dir)
	}
	secretValues := make([]string, 0, len(resolvedSecrets))
	for _, value := range resolvedSecrets {
		secretValues = append(secretValues, value)
	}
	return e.plan(ctx, run, stack, dir, secretValues)
}

func (e *Executor) plan(ctx context.Context, run Run, stack Stack, dir string, secretValues []string) error {
	planPath := filepath.Join(dir, run.ID+".tfplan")
	defer os.Remove(planPath)
	if _, err := e.command(ctx, stack, dir, "plan", "-input=false", "-no-color", "-lock-timeout=30s", "-out="+planPath); err != nil {
		return err
	}
	binary, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	raw, err := e.command(ctx, stack, dir, "show", "-json", planPath)
	if err != nil {
		return err
	}
	check, err := e.Policy(ctx, stack, raw)
	if err != nil {
		return fmt.Errorf("policy evaluation unavailable: %w", err)
	}
	changes, err := summarize(raw, e.Config.Modules[stack.Module].PublicAttributes, secretValues...)
	if err != nil {
		return err
	}
	if err := e.Store.SaveArtifact(ctx, run.ID, "plan", binary); err != nil {
		return err
	}
	if err := e.Store.SaveArtifact(ctx, run.ID, "plan-json", raw); err != nil {
		return err
	}
	// Verify a read-back before making this plan approvable.
	readBack, err := e.Store.Artifact(ctx, run.ID, "plan")
	if err != nil || digest(readBack) != digest(binary) {
		return errors.New("durable plan artifact failed integrity verification")
	}
	_, err = e.Store.UpdateRun(ctx, run.ID, "worker", "run.planned", func(r *Run, current *Stack) error {
		if r.Status != "Planning" {
			return ErrConflict
		}
		r.PlanDigest, r.PolicyDigest, r.PolicyFindings, r.Changes = digest(binary), check.Digest, check.Findings, changes
		switch {
		case current.Generation != r.Generation:
			r.Status, r.Reason = "Stale", "desired generation changed during planning"
		case !check.Allowed:
			r.Status, r.Reason = "Denied", "required plan policy denied this change"
		case r.Kind == "drift" && len(changes) > 0:
			r.Status, r.Reason = "Drifted", "configuration differs; no apply is scheduled"
		case r.Kind == "drift":
			r.Status, r.Reason = "Succeeded", "no drift detected"
		default:
			r.Status = "AwaitingApproval"
			expiry := time.Now().UTC().Add(time.Duration(e.Config.ApprovalTTLMinutes) * time.Minute)
			r.ApprovalExpires = &expiry
		}
		return nil
	})
	return err
}

func (e *Executor) apply(ctx context.Context, run Run, stack Stack, dir string) error {
	if err := e.authorizeApproval(ctx, run, stack); err != nil {
		return err
	}
	binary, err := e.Store.Artifact(ctx, run.ID, "plan")
	if err != nil {
		return err
	}
	if digest(binary) != run.PlanDigest {
		return errors.New("approved plan integrity mismatch")
	}
	raw, err := e.Store.Artifact(ctx, run.ID, "plan-json")
	if err != nil {
		return err
	}
	check, err := e.Policy(ctx, stack, raw)
	if err != nil || !check.Allowed || check.Digest != run.PolicyDigest {
		return errors.New("policy changed, denied or unavailable; a fresh plan is required")
	}
	run, err = e.Store.UpdateRun(ctx, run.ID, "worker", "apply.preflight", func(current *Run, desired *Stack) error {
		fingerprint, err := e.Config.ContextDigest(*desired)
		if err != nil {
			return err
		}
		if current.Status != "Applying" || current.Generation != desired.Generation ||
			current.ContextDigest != fingerprint || current.PlanDigest != run.PlanDigest ||
			current.ApprovedBy != run.ApprovedBy || current.PolicyDigest != check.Digest {
			return errors.New("approved execution context changed during worker preparation")
		}
		return e.authorizeApproval(ctx, *current, *desired)
	})
	if err != nil {
		return err
	}
	planPath := filepath.Join(dir, run.ID+".approved.tfplan")
	if err := os.WriteFile(planPath, binary, 0600); err != nil {
		return err
	}
	defer os.Remove(planPath)
	if err := e.authorizeApproval(ctx, run, stack); err != nil {
		return err
	}
	// No planning command is allowed in this path.
	if _, err := e.command(ctx, stack, dir, "apply", "-input=false", "-no-color", "-lock-timeout=30s", planPath); err != nil {
		return err
	}
	// Verification is a new read-only plan, never an apply or an approval replay.
	if err := e.verify(ctx, run, stack, dir, "verification"); err != nil {
		return err
	}
	_, err = e.Store.UpdateRun(ctx, run.ID, "worker", "run.verified", func(r *Run, current *Stack) error {
		if r.Status != "Applying" {
			return ErrConflict
		}
		r.Status, r.Reason = "Succeeded", "saved plan applied and a read-only plan verified no remaining changes"
		if current.Generation != r.Generation {
			r.Reason += "; a newer desired generation still needs review"
		}
		return nil
	})
	return err
}

func (e *Executor) authorizeApproval(ctx context.Context, run Run, stack Stack) error {
	if e.AuthorizeApproval == nil {
		return errors.New("approval authority revalidation is not configured")
	}
	raw, err := e.Store.Artifact(ctx, run.ID, "approval-grant")
	if err != nil {
		return errors.New("immutable approval grant is missing or unreadable")
	}
	var grant ApprovalGrant
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&grant); err != nil {
		return errors.New("immutable approval grant is malformed")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("immutable approval grant contains trailing data")
	}
	if err := validateApprovalGrant(grant, run, time.Now()); err != nil {
		return err
	}
	if err := e.AuthorizeApproval(grant, run, stack); err != nil {
		return fmt.Errorf("approval authority no longer authorizes this plan: %w", err)
	}
	return nil
}

func validateApprovalGrant(grant ApprovalGrant, run Run, now time.Time) error {
	requester := run.ApprovalRequester()
	if requester == "" || grant.RequestedBy != requester ||
		grant.Subject == "" || grant.Subject != run.ApprovedBy ||
		(grant.Subject == run.RequestedBy || grant.Subject == requester) != grant.SelfApproval ||
		grant.RunID == "" || grant.RunID != run.ID || grant.PlanDigest == "" || grant.PlanDigest != run.PlanDigest ||
		strings.TrimSpace(grant.ContextDigest) == "" {
		return errors.New("approval grant does not match the reviewed run and plan")
	}
	if grant.ExpiresAt.IsZero() || !grant.ExpiresAt.After(now) || run.ApprovalExpires == nil ||
		!run.ApprovalExpires.After(now) || run.ApprovalExpires.After(grant.ExpiresAt) {
		return errors.New("approval grant is missing, expired or exceeds the verified identity lifetime")
	}
	return nil
}

func (e *Executor) verify(ctx context.Context, run Run, stack Stack, dir, artifactKind string) error {
	path := filepath.Join(dir, run.ID+".verification.tfplan")
	defer os.Remove(path)
	if _, err := e.command(ctx, stack, dir, "plan", "-input=false", "-no-color", "-lock-timeout=30s", "-out="+path); err != nil {
		return err
	}
	raw, err := e.command(ctx, stack, dir, "show", "-json", path)
	if err != nil {
		return err
	}
	changes, err := summarize(raw, nil)
	if err != nil {
		return err
	}
	if len(changes) > 0 {
		return errors.New("verification found remaining changes; fresh review required")
	}
	return e.Store.SaveArtifact(ctx, run.ID, artifactKind, raw)
}

func (e *Executor) recover(ctx context.Context, run Run, stack Stack, dir string) error {
	// The controller requires a terminal old Job and an explicit authorized
	// operator attestation before this inspection-only job can start.
	err := e.verify(ctx, run, stack, dir, "recovery-verification-"+run.WorkerClaim)
	_, updateErr := e.Store.UpdateRun(ctx, run.ID, "worker", "run.reconciled", func(r *Run, _ *Stack) error {
		if r.Status != "Reconciling" {
			return ErrConflict
		}
		if err != nil {
			r.Status, r.Reason = "Blocked", "inspection did not prove completion; investigate provider operation and state lock before releasing for a fresh plan"
		} else {
			r.Status, r.Reason = "Succeeded", "read-only recovery verified no remaining changes; old apply was not replayed"
		}
		return nil
	})
	return updateErr
}

func summarize(raw []byte, public []string, secretValues ...string) ([]Change, error) {
	var plan struct {
		FormatVersion   string `json:"format_version"`
		ResourceChanges []struct {
			Address string `json:"address"`
			Change  struct {
				Actions         []string `json:"actions"`
				Before, After   map[string]json.RawMessage
				BeforeSensitive any `json:"before_sensitive"`
				AfterSensitive  any `json:"after_sensitive"`
			} `json:"change"`
		} `json:"resource_changes"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil || plan.FormatVersion == "" {
		return nil, errors.New("engine returned an invalid structured plan")
	}
	out := []Change{}
	for _, resource := range plan.ResourceChanges {
		if len(resource.Change.Actions) == 1 && resource.Change.Actions[0] == "no-op" {
			continue
		}
		before := safeAttributes(resource.Change.Before, resource.Change.BeforeSensitive, public, secretValues...)
		after := safeAttributes(resource.Change.After, resource.Change.AfterSensitive, public, secretValues...)
		out = append(out, Change{Address: resource.Address, Actions: resource.Change.Actions, Before: before, After: after})
	}
	return out, nil
}

func safeAttributes(values map[string]json.RawMessage, sensitive any, public []string, secretValues ...string) json.RawMessage {
	out := map[string]json.RawMessage{}
	if sensitive == true {
		body, _ := json.Marshal(out)
		return body
	}
	mask, _ := sensitive.(map[string]any)
	for _, key := range public {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") || anySensitive(mask[key]) {
			continue
		}
		if value, ok := values[key]; ok {
			var decoded any
			if json.Unmarshal(value, &decoded) != nil || containsPrivateValue(decoded, secretValues) {
				continue
			}
			out[key] = value
		}
	}
	body, _ := json.Marshal(out)
	return body
}

func containsPrivateValue(value any, secretValues []string) bool {
	switch typed := value.(type) {
	case string:
		for _, secret := range secretValues {
			if secret != "" && strings.Contains(typed, secret) {
				return true
			}
		}
	case map[string]any:
		for key, child := range typed {
			lower := strings.ToLower(key)
			if strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") ||
				containsPrivateValue(key, secretValues) || containsPrivateValue(child, secretValues) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if containsPrivateValue(child, secretValues) {
				return true
			}
		}
	}
	return false
}

func anySensitive(v any) bool {
	switch value := v.(type) {
	case bool:
		return value
	case map[string]any:
		for _, child := range value {
			if anySensitive(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if anySensitive(child) {
				return true
			}
		}
	}
	return false
}
