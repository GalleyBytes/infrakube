package platform

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict with current state")
)

type Store struct {
	db   *sql.DB
	aead cipher.AEAD
}

func OpenStore(ctx context.Context, dsn string, key []byte) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("explicit metadata database URL is required")
	}
	if len(key) != 32 {
		return nil, errors.New("artifact key must contain exactly 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, errors.New("invalid metadata database configuration")
	}
	db.SetMaxOpenConns(8)
	db.SetConnMaxLifetime(15 * time.Minute)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect metadata database: %w", err)
	}
	return &Store{db: db, aead: aead}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return err
	}
	if schema == "pg_catalog" || strings.HasPrefix(schema, "pg_temp_") || strings.HasPrefix(schema, "pg_toast") {
		return errors.New("platform requires a persistent, administrator-owned schema")
	}
	// Definer functions capture only the trusted schema and system catalogs.
	// In particular, pg_temp must never precede persistent platform tables.
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path',$1,true)`,
		platformSQLIdentifier(schema)+", pg_catalog, pg_temp"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `REVOKE CREATE ON SCHEMA `+platformSQLIdentifier(schema)+` FROM PUBLIC`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS platform_stacks (id text PRIMARY KEY, document jsonb NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS platform_stack_namespace ON platform_stacks((document->>'namespace'));
CREATE TABLE IF NOT EXISTS platform_manifest_identity (stack_id text PRIMARY KEY REFERENCES platform_stacks(id), uid text NOT NULL);
CREATE TABLE IF NOT EXISTS platform_runs (
 id text PRIMARY KEY, stack_id text NOT NULL REFERENCES platform_stacks(id),
 document jsonb NOT NULL, created_at timestamptz NOT NULL DEFAULT now());
CREATE INDEX IF NOT EXISTS platform_runs_stack ON platform_runs(stack_id,created_at);
CREATE INDEX IF NOT EXISTS platform_runs_kind ON platform_runs(stack_id,(document->>'kind'),created_at DESC,id DESC);
CREATE TABLE IF NOT EXISTS platform_artifacts (
 run_id text NOT NULL REFERENCES platform_runs(id), kind text NOT NULL,
 content bytea NOT NULL, PRIMARY KEY(run_id,kind));
CREATE TABLE IF NOT EXISTS platform_audit (
 sequence bigserial PRIMARY KEY, document jsonb NOT NULL,
 previous_hash text NOT NULL, hash text NOT NULL);
CREATE INDEX IF NOT EXISTS platform_audit_stack ON platform_audit((document->>'stackId'),sequence DESC);
CREATE OR REPLACE FUNCTION platform_audit_immutable() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN RAISE EXCEPTION 'audit records are append only'; END; $$;
DROP TRIGGER IF EXISTS platform_audit_immutable ON platform_audit;
CREATE TRIGGER platform_audit_immutable BEFORE UPDATE OR DELETE OR TRUNCATE ON platform_audit
FOR EACH STATEMENT EXECUTE FUNCTION platform_audit_immutable();
CREATE TABLE IF NOT EXISTS platform_worker_scopes (
 role_name text PRIMARY KEY, namespace text NOT NULL);
CREATE TABLE IF NOT EXISTS platform_administration (
 id boolean PRIMARY KEY CHECK(id), revision bigint NOT NULL CHECK(revision > 0), document jsonb NOT NULL);
CREATE TABLE IF NOT EXISTS platform_module_administration (
 module text PRIMARY KEY, revision bigint NOT NULL CHECK(revision >= 0), document jsonb NOT NULL);
REVOKE ALL ON TABLE platform_stacks,platform_manifest_identity,platform_runs,platform_artifacts,
 platform_audit,platform_worker_scopes,platform_administration,platform_module_administration FROM PUBLIC;
REVOKE ALL ON SEQUENCE platform_audit_sequence_seq FROM PUBLIC;

CREATE OR REPLACE FUNCTION platform_worker_namespace() RETURNS text
LANGUAGE sql STABLE SECURITY DEFINER SET search_path FROM CURRENT AS
$$ SELECT namespace FROM platform_worker_scopes WHERE role_name = SESSION_USER::text $$;
REVOKE ALL ON FUNCTION platform_worker_namespace() FROM PUBLIC;

ALTER TABLE platform_stacks ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_artifacts ENABLE ROW LEVEL SECURITY;
ALTER TABLE platform_audit ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS platform_worker_stack_read ON platform_stacks;
CREATE POLICY platform_worker_stack_read ON platform_stacks FOR SELECT
 USING (document->>'namespace' = platform_worker_namespace());
DROP POLICY IF EXISTS platform_worker_stack_update ON platform_stacks;
CREATE POLICY platform_worker_stack_update ON platform_stacks FOR UPDATE
 USING (document->>'namespace' = platform_worker_namespace())
 WITH CHECK (document->>'namespace' = platform_worker_namespace());
DROP POLICY IF EXISTS platform_worker_run_read ON platform_runs;
CREATE POLICY platform_worker_run_read ON platform_runs FOR SELECT
 USING (EXISTS (SELECT 1 FROM platform_stacks WHERE id = platform_runs.stack_id));
DROP POLICY IF EXISTS platform_worker_run_update ON platform_runs;
CREATE POLICY platform_worker_run_update ON platform_runs FOR UPDATE
 USING (EXISTS (SELECT 1 FROM platform_stacks WHERE id = platform_runs.stack_id))
 WITH CHECK (EXISTS (SELECT 1 FROM platform_stacks WHERE id = platform_runs.stack_id));
DROP POLICY IF EXISTS platform_worker_artifact_read ON platform_artifacts;
CREATE POLICY platform_worker_artifact_read ON platform_artifacts FOR SELECT
 USING (EXISTS (SELECT 1 FROM platform_runs WHERE id = platform_artifacts.run_id));
DROP POLICY IF EXISTS platform_worker_artifact_insert ON platform_artifacts;
CREATE POLICY platform_worker_artifact_insert ON platform_artifacts FOR INSERT
 WITH CHECK (EXISTS (SELECT 1 FROM platform_runs WHERE id = platform_artifacts.run_id));
DROP POLICY IF EXISTS platform_worker_audit_read ON platform_audit;
CREATE POLICY platform_worker_audit_read ON platform_audit FOR SELECT
 USING (EXISTS (SELECT 1 FROM platform_stacks WHERE id = platform_audit.document->>'stackId'));

CREATE OR REPLACE FUNCTION platform_append_audit(original_body text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path FROM CURRENT AS
$$
DECLARE
 audit_document jsonb;
 previous text;
 worker_namespace text;
BEGIN
 audit_document := original_body::jsonb;
 IF jsonb_typeof(audit_document) IS DISTINCT FROM 'object' THEN
  RAISE EXCEPTION 'audit document must be an object';
 END IF;
 IF SESSION_USER <> CURRENT_USER THEN
  worker_namespace := platform_worker_namespace();
  IF worker_namespace IS NULL OR NOT EXISTS (
   SELECT 1 FROM platform_stacks
   WHERE id = audit_document->>'stackId' AND document->>'namespace' = worker_namespace
  ) THEN
   RAISE EXCEPTION 'audit stack is outside the worker namespace' USING ERRCODE = '42501';
  END IF;
  IF coalesce(audit_document->>'runId','') <> '' AND NOT EXISTS (
   SELECT 1 FROM platform_runs
   WHERE id = audit_document->>'runId' AND stack_id = audit_document->>'stackId'
  ) THEN
   RAISE EXCEPTION 'audit run is outside the worker stack' USING ERRCODE = '42501';
  END IF;
 END IF;
 PERFORM pg_advisory_xact_lock(76103421);
 SELECT hash INTO previous FROM platform_audit ORDER BY sequence DESC LIMIT 1;
 previous := coalesce(previous,'');
 INSERT INTO platform_audit(document,previous_hash,hash)
 VALUES(audit_document,previous,encode(sha256(convert_to(previous || original_body,'UTF8')),'hex'));
END;
$$;
REVOKE ALL ON FUNCTION platform_append_audit(text) FROM PUBLIC;
REVOKE ALL ON FUNCTION platform_audit_immutable() FROM PUBLIC;
`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

var (
	workerRoleIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
	workerNamespaceName  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
)

func platformSQLIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// ConfigureWorkerRole binds an existing, dedicated LOGIN role permanently to
// one namespace. The API login must own the platform schema, tables and definer
// functions. Worker roles must have no memberships, ownership or elevated role
// attributes; bootstrap administrators remain trusted to preserve those facts.
func (s *Store) ConfigureWorkerRole(ctx context.Context, roleName, namespace string) error {
	if !workerRoleIdentifier.MatchString(roleName) || strings.HasPrefix(strings.ToLower(roleName), "pg_") || !workerNamespaceName.MatchString(namespace) {
		return errors.New("worker role and namespace must be valid dedicated identifiers")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var schema string
	if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.current_schema()`).Scan(&schema); err != nil {
		return err
	}
	var safe bool
	if err := tx.QueryRowContext(ctx, `
SELECT r.rolcanlogin AND NOT (r.rolsuper OR r.rolbypassrls OR r.rolcreaterole OR r.rolcreatedb OR r.rolreplication)
 AND r.rolname <> CURRENT_USER
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_auth_members WHERE member = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = current_database() AND datdba = r.oid)
 AND NOT has_database_privilege(r.oid,current_database(),'CREATE')
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $2 AND nspowner = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $2 AND c.relowner = r.oid)
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
  WHERE n.nspname = $2 AND p.proowner = r.oid)
FROM pg_catalog.pg_roles r WHERE r.rolname = $1`, roleName, schema).Scan(&safe); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("worker role must already exist")
		}
		return err
	}
	if !safe {
		return errors.New("worker role must be a dedicated nonprivileged login without memberships or platform ownership")
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO platform_worker_scopes(role_name,namespace) VALUES($1,$2)
 ON CONFLICT(role_name) DO NOTHING`, roleName, namespace); err != nil {
		return err
	}
	var assigned string
	if err := tx.QueryRowContext(ctx, `SELECT namespace FROM platform_worker_scopes WHERE role_name=$1 FOR UPDATE`, roleName).Scan(&assigned); err != nil {
		return err
	}
	if assigned != namespace {
		return fmt.Errorf("%w: a worker role cannot be remapped to another namespace", ErrConflict)
	}
	qualified := platformSQLIdentifier(schema) + "."
	role := platformSQLIdentifier(roleName)
	statements := []string{
		`REVOKE ALL ON TABLE ` + qualified + `platform_stacks,` + qualified + `platform_runs,` +
			qualified + `platform_artifacts,` + qualified + `platform_audit,` +
			qualified + `platform_worker_scopes,` + qualified + `platform_manifest_identity,` + qualified + `platform_administration,` + qualified + `platform_module_administration FROM ` + role,
		`REVOKE ALL ON SEQUENCE ` + qualified + `platform_audit_sequence_seq FROM ` + role,
		`REVOKE CREATE ON SCHEMA ` + platformSQLIdentifier(schema) + ` FROM ` + role,
		`GRANT USAGE ON SCHEMA ` + platformSQLIdentifier(schema) + ` TO ` + role,
		`GRANT SELECT, UPDATE ON TABLE ` + qualified + `platform_stacks,` + qualified + `platform_runs TO ` + role,
		`GRANT SELECT, INSERT ON TABLE ` + qualified + `platform_artifacts TO ` + role,
		`GRANT SELECT ON TABLE ` + qualified + `platform_audit TO ` + role,
		`GRANT SELECT ON TABLE ` + qualified + `platform_administration TO ` + role,
		`GRANT SELECT ON TABLE ` + qualified + `platform_module_administration TO ` + role,
		`GRANT EXECUTE ON FUNCTION ` + qualified + `platform_worker_namespace(),` + qualified + `platform_append_audit(text) TO ` + role,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	var canCreate bool
	if err := tx.QueryRowContext(ctx, `SELECT has_schema_privilege($1,$2,'CREATE')`, roleName, schema).Scan(&canCreate); err != nil {
		return err
	}
	if canCreate {
		return errors.New("worker role retains schema creation privileges")
	}
	return tx.Commit()
}

func newID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("operating system randomness unavailable")
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

func digest(v []byte) string {
	h := sha256.Sum256(v)
	return hex.EncodeToString(h[:])
}

func (s *Store) encrypt(runID, kind string, data []byte) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("operating system randomness unavailable")
	}
	return s.aead.Seal(nonce, nonce, data, []byte(runID+":"+kind))
}

func (s *Store) decrypt(runID, kind string, data []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(data) < n {
		return nil, errors.New("encrypted artifact truncated")
	}
	return s.aead.Open(nil, data[:n], data[n:], []byte(runID+":"+kind))
}

func appendAudit(ctx context.Context, tx *sql.Tx, a Audit) error {
	a.Time = time.Now().UTC()
	a.Sequence = 0
	body, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `SELECT platform_append_audit($1)`, string(body))
	return err
}

func (s *Store) Stacks(ctx context.Context) ([]Stack, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM platform_stacks ORDER BY document->>'team',document->>'name'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Stack{}
	for rows.Next() {
		var body []byte
		var v Stack
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) Stack(ctx context.Context, id string) (Stack, error) {
	var out Stack
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT document FROM platform_stacks WHERE id=$1`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(body, &out)
	}
	return out, err
}

func (s *Store) PutStack(ctx context.Context, stack Stack, actor string) (Stack, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return stack, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, stack.ID); err != nil {
		return stack, err
	}
	var body []byte
	var old Stack
	err = tx.QueryRowContext(ctx, `SELECT document FROM platform_stacks WHERE id=$1 FOR UPDATE`, stack.ID).Scan(&body)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return stack, err
	}
	if err == nil {
		if err := json.Unmarshal(body, &old); err != nil {
			return stack, err
		}
		if old.Team != stack.Team || old.Namespace != stack.Namespace || old.Engine != stack.Engine {
			return stack, errors.New("team, namespace and engine are immutable")
		}
		stack.Generation = old.Generation + 1
		stack.ObservedGeneration = old.ObservedGeneration
		stack.LatestRun = old.LatestRun
	} else {
		stack.Generation = 1
	}
	stack.Status = "Pending"
	stack.UpdatedAt = time.Now().UTC()
	body, err = json.Marshal(stack)
	if err != nil {
		return stack, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO platform_stacks(id,document) VALUES($1,$2)
 ON CONFLICT(id) DO UPDATE SET document=EXCLUDED.document`, stack.ID, body); err != nil {
		return stack, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE platform_runs SET document=jsonb_set(jsonb_set(document,'{status}','"Stale"'),'{reason}','"desired configuration changed; request a fresh plan"')
 WHERE stack_id=$1 AND document->>'status' IN ('Queued','AwaitingApproval','Approved')`, stack.ID); err != nil {
		return stack, err
	}
	if err = appendAudit(ctx, tx, Audit{Actor: actor, Action: "stack.configure", StackID: stack.ID, Detail: "desired configuration updated"}); err != nil {
		return stack, err
	}
	return stack, tx.Commit()
}

func (s *Store) Run(ctx context.Context, id string) (Run, error) {
	var out Run
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT document FROM platform_runs WHERE id=$1`, id).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return out, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(body, &out)
	}
	return out, err
}

func (s *Store) Runs(ctx context.Context, stackID string) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM platform_runs WHERE ($1='' OR stack_id=$1) ORDER BY created_at DESC LIMIT 200`, stackID)
	if err != nil {
		return nil, err
	}

	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var body []byte
		var v Run
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func terminal(status string) bool {
	switch status {
	case "Succeeded", "Failed", "Denied", "Stale", "Drifted", "Canceled":
		return true
	default:
		return false
	}
}

func (s *Store) ActiveRuns(ctx context.Context) ([]Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM platform_runs
 WHERE document->>'status' IN ('Queued','Approved','Planning','Applying','Reconciling','AwaitingApproval')
 ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		var body []byte
		var run Run
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(body, &run); err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Store) CreateRun(ctx context.Context, stackID, kind, actor, contextDigest string) (Run, error) {
	var run Run
	if kind != "plan" && kind != "drift" {
		return run, errors.New("run kind must be plan or drift; deletion never destroys infrastructure")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return run, err
	}
	defer tx.Rollback()
	var body []byte
	if err := tx.QueryRowContext(ctx, `SELECT document FROM platform_stacks WHERE id=$1 FOR UPDATE`, stackID).Scan(&body); err != nil {
		return run, err
	}
	var stack Stack
	if err := json.Unmarshal(body, &stack); err != nil {
		return run, err
	}
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM platform_runs WHERE stack_id=$1
 AND document->>'status' NOT IN ('Succeeded','Failed','Denied','Stale','Drifted','Canceled'))`, stackID).Scan(&active); err != nil {
		return run, err
	}
	if active {
		return run, fmt.Errorf("%w: stack already has an active or blocked run", ErrConflict)
	}
	now := time.Now().UTC()
	run = Run{ID: newID("run"), StackID: stackID, Kind: kind, Status: "Queued", Generation: stack.Generation,
		ContextDigest: contextDigest, RequestedBy: actor, Changes: []Change{}, CreatedAt: now, UpdatedAt: now}
	body, _ = json.Marshal(run)
	if _, err = tx.ExecContext(ctx, `INSERT INTO platform_runs(id,stack_id,document) VALUES($1,$2,$3)`, run.ID, stackID, body); err != nil {
		return run, err
	}
	stack.LatestRun, stack.Status = run.ID, "Queued"
	body, _ = json.Marshal(stack)
	if _, err = tx.ExecContext(ctx, `UPDATE platform_stacks SET document=$2 WHERE id=$1`, stackID, body); err != nil {
		return run, err
	}
	if err = appendAudit(ctx, tx, Audit{Actor: actor, Action: "run.create", StackID: stackID, RunID: run.ID, Detail: kind}); err != nil {
		return run, err
	}
	return run, tx.Commit()
}

func (s *Store) UpdateRun(ctx context.Context, id, actor, action string, fn func(*Run, *Stack) error) (Run, error) {
	return s.UpdateRunWithArtifacts(ctx, id, actor, action, func(run *Run, stack *Stack) (map[string][]byte, error) {
		return nil, fn(run, stack)
	})
}

// UpdateRunWithArtifacts commits state, encrypted insert-only artifacts and the
// audit event in one transaction. Any artifact conflict rolls back everything.
func (s *Store) UpdateRunWithArtifacts(ctx context.Context, id, actor, action string, fn func(*Run, *Stack) (map[string][]byte, error)) (Run, error) {
	return s.updateRunWithAuthority(ctx, id, actor, action, 0, fn)
}

func (s *Store) updateRunWithAuthority(ctx context.Context, id, actor, action string, revision int64, fn func(*Run, *Stack) (map[string][]byte, error), modules ...ModuleAdministration) (Run, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	var run Run
	if err != nil {
		return run, err
	}
	defer tx.Rollback()
	if err := checkAdministrationRevision(ctx, tx, revision); err != nil {
		return run, err
	}
	for _, module := range modules {
		if err := checkModuleRevision(ctx, tx, module); err != nil {
			return run, err
		}
	}
	var stackID string
	if err := tx.QueryRowContext(ctx, `SELECT stack_id FROM platform_runs WHERE id=$1`, id).Scan(&stackID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return run, ErrNotFound
		}
		return run, err
	}
	var sb, rb []byte
	// Lock order matches CreateRun to avoid stack/run deadlocks.
	if err := tx.QueryRowContext(ctx, `SELECT document FROM platform_stacks WHERE id=$1 FOR UPDATE`, stackID).Scan(&sb); err != nil {
		return run, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT document FROM platform_runs WHERE id=$1 FOR UPDATE`, id).Scan(&rb); err != nil {
		return run, err
	}
	var stack Stack
	if err = json.Unmarshal(sb, &stack); err != nil {
		return run, err
	}
	if err = json.Unmarshal(rb, &run); err != nil {
		return run, err
	}
	artifacts, err := fn(&run, &stack)
	if err != nil {
		return run, err
	}
	for kind, body := range artifacts {
		if kind == "" {
			return run, errors.New("artifact kind must not be empty")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO platform_artifacts(run_id,kind,content) VALUES($1,$2,$3)`,
			id, kind, s.encrypt(id, kind, body)); err != nil {
			return run, err
		}
	}
	run.UpdatedAt = time.Now().UTC()
	if stack.LatestRun == run.ID {
		stack.Status = run.Status
		stack.UpdatedAt = run.UpdatedAt
		if run.Status == "Succeeded" && stack.Generation == run.Generation {
			stack.ObservedGeneration = run.Generation
		}
	}
	rb, _ = json.Marshal(run)
	sb, _ = json.Marshal(stack)
	if _, err = tx.ExecContext(ctx, `UPDATE platform_runs SET document=$2 WHERE id=$1`, id, rb); err != nil {
		return run, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE platform_stacks SET document=$2 WHERE id=$1`, stackID, sb); err != nil {
		return run, err
	}
	detail := run.Status
	if action == "run.approve" {
		body, err := json.Marshal(map[string]any{"status": run.Status, "approvalMode": run.ApprovalMode,
			"requester": run.ApprovalRequester(), "approver": run.ApprovedBy, "authorityRevision": revision})
		if err != nil {
			return run, err
		}
		detail = string(body)
	}
	if err = appendAudit(ctx, tx, Audit{Actor: actor, Action: action, StackID: stackID, RunID: id, Digest: run.PlanDigest, Detail: detail}); err != nil {
		return run, err
	}
	return run, tx.Commit()
}

func (s *Store) SaveArtifact(ctx context.Context, runID, kind string, body []byte) error {
	// Immutable per-run artifacts cannot be overwritten by a replaying worker.
	_, err := s.db.ExecContext(ctx, `INSERT INTO platform_artifacts(run_id,kind,content) VALUES($1,$2,$3)`,
		runID, kind, s.encrypt(runID, kind, body))
	return err
}

func (s *Store) Artifact(ctx context.Context, runID, kind string) ([]byte, error) {
	var body []byte
	err := s.db.QueryRowContext(ctx, `SELECT content FROM platform_artifacts WHERE run_id=$1 AND kind=$2`, runID, kind).Scan(&body)
	if err != nil {
		return nil, err
	}
	return s.decrypt(runID, kind, body)
}

func (s *Store) Audit(ctx context.Context, stackID string) ([]Audit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sequence,document FROM platform_audit
 WHERE ($1='' OR document->>'stackId'=$1) ORDER BY sequence DESC LIMIT 500`, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Audit{}
	for rows.Next() {
		var a Audit
		var body []byte
		if err := rows.Scan(&a.Sequence, &body); err != nil {
			return nil, err
		}
		sequence := a.Sequence
		if err := json.Unmarshal(body, &a); err != nil {
			return nil, err
		}
		a.Sequence = sequence
		out = append(out, a)
	}
	return out, rows.Err()
}
