package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
)

func isolationWorker(t *testing.T, owner *Store, namespace string) (*Store, string, string) {
	t.Helper()
	ctx := context.Background()
	role := strings.ReplaceAll(newID("platform_worker_test"), "-", "_")
	password := newID("private")
	if _, err := owner.db.ExecContext(ctx, `CREATE ROLE `+platformSQLIdentifier(role)+
		` LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD '`+password+`'`); err != nil {
		t.Fatal("create dedicated test worker role:", err)
	}
	var worker *Store
	t.Cleanup(func() {
		if worker != nil {
			worker.Close()
		}
		if _, err := owner.db.ExecContext(ctx, `DROP OWNED BY `+platformSQLIdentifier(role)); err != nil {
			t.Error("revoke temporary worker grants:", err)
		}
		if _, err := owner.db.ExecContext(ctx, `DROP ROLE `+platformSQLIdentifier(role)); err != nil {
			t.Error("drop temporary worker role:", err)
		}
	})
	if err := owner.ConfigureWorkerRole(ctx, role, namespace); err != nil {
		t.Fatal("configure worker scope:", err)
	}
	var schema string
	if err := owner.db.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(os.Getenv("INFRAKUBE_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("parse test database URL")
	}
	dsn.User = url.UserPassword(role, password)
	query := dsn.Query()
	query.Set("search_path", schema)
	dsn.RawQuery = query.Encode()
	worker, err = OpenStore(ctx, dsn.String(), make([]byte, 32))
	if err != nil {
		t.Fatal("connect scoped worker:", err)
	}
	worker.aead = owner.aead
	return worker, role, schema
}

func isolationStack(t *testing.T, store *Store, name string) (Stack, Run) {
	t.Helper()
	ctx := context.Background()
	stack, err := store.PutStack(ctx, Stack{ID: name, Name: name, Namespace: name, Team: name, Engine: "tofu"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.CreateRun(ctx, stack.ID, "plan", "alice", "context-"+name)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveArtifact(ctx, run.ID, "plan", []byte("private-"+name)); err != nil {
		t.Fatal(err)
	}
	return stack, run
}

func TestWorkerDatabaseNamespaceIsolation(t *testing.T) {
	owner := testStore(t)
	ctx := context.Background()
	first, firstRun := isolationStack(t, owner, "tenant-a")
	second, secondRun := isolationStack(t, owner, "tenant-b")
	workerA, roleA, _ := isolationWorker(t, owner, first.Namespace)
	workerB, _, _ := isolationWorker(t, owner, second.Namespace)
	for _, tt := range []struct {
		name             string
		worker           *Store
		own, other       Stack
		ownRun, otherRun Run
	}{
		{"tenant-a", workerA, first, second, firstRun, secondRun},
		{"tenant-b", workerB, second, first, secondRun, firstRun},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stacks, err := tt.worker.Stacks(ctx)
			if err != nil || len(stacks) != 1 || stacks[0].ID != tt.own.ID {
				t.Fatalf("worker stack visibility escaped namespace: %+v %v", stacks, err)
			}
			if _, err := tt.worker.Stack(ctx, tt.other.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("cross-namespace stack visible", err)
			}
			runs, err := tt.worker.Runs(ctx, "")
			if err != nil || len(runs) != 1 || runs[0].ID != tt.ownRun.ID {
				t.Fatalf("worker run visibility escaped namespace: %+v %v", runs, err)
			}
			if _, err := tt.worker.Run(ctx, tt.otherRun.ID); !errors.Is(err, ErrNotFound) {
				t.Fatal("cross-namespace run visible", err)
			}
			if raw, err := tt.worker.Artifact(ctx, tt.ownRun.ID, "plan"); err != nil || string(raw) != "private-"+tt.own.ID {
				t.Fatal("own encrypted artifact unavailable", err)
			}
			if _, err := tt.worker.Artifact(ctx, tt.otherRun.ID, "plan"); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("cross-namespace artifact visible", err)
			}
			if err := tt.worker.SaveArtifact(ctx, tt.otherRun.ID, "worker-test", []byte("forbidden")); err == nil {
				t.Fatal("worker inserted a cross-namespace artifact")
			}
			if err := tt.worker.SaveArtifact(ctx, tt.ownRun.ID, "worker-test", []byte("own-result")); err != nil {
				t.Fatal("worker could not insert own artifact", err)
			}
			if err := tt.worker.SaveArtifact(ctx, tt.ownRun.ID, "worker-test", []byte("replacement")); err == nil {
				t.Fatal("worker overwrote an immutable artifact")
			}
			updated, err := tt.worker.UpdateRun(ctx, tt.ownRun.ID, "worker", "worker.isolation-test", func(run *Run, _ *Stack) error {
				run.Reason = "scoped execution"
				return nil
			})
			if err != nil || updated.Reason != "scoped execution" {
				t.Fatal("scoped worker update and audit failed", err)
			}
			if _, err := tt.worker.UpdateRun(ctx, tt.otherRun.ID, "worker", "worker.forbidden", func(run *Run, _ *Stack) error {
				run.Reason = "cross-namespace mutation"
				return nil
			}); !errors.Is(err, ErrNotFound) {
				t.Fatal("worker mutated a cross-namespace run", err)
			}
			for _, target := range []struct{ table, id string }{
				{"platform_stacks", tt.other.ID},
				{"platform_runs", tt.otherRun.ID},
			} {
				result, err := tt.worker.db.ExecContext(ctx, `UPDATE `+target.table+` SET document='{}' WHERE id=$1`, target.id)
				if err != nil {
					t.Fatal(err)
				}
				if rows, err := result.RowsAffected(); err != nil || rows != 0 {
					t.Fatal("raw SQL bypassed scoped update visibility", rows, err)
				}
			}
			if _, err := tt.worker.db.ExecContext(ctx, `UPDATE platform_stacks SET document=jsonb_set(document,'{namespace}',to_jsonb($1::text)) WHERE id=$2`,
				tt.other.Namespace, tt.own.ID); err == nil {
				t.Fatal("worker moved a stack across namespace boundaries")
			}
			if _, err := tt.worker.db.ExecContext(ctx, `UPDATE platform_runs SET stack_id=$1 WHERE id=$2`, tt.other.ID, tt.ownRun.ID); err == nil {
				t.Fatal("worker moved a run to an invisible stack")
			}
			for _, statement := range []string{
				`INSERT INTO platform_stacks(id,document) VALUES('forbidden','{}')`,
				`INSERT INTO platform_runs(id,stack_id,document) VALUES('forbidden','` + tt.own.ID + `','{}')`,
				`INSERT INTO platform_audit(document,previous_hash,hash) VALUES('{}','','forged')`,
				`UPDATE platform_audit SET hash='forged'`,
				`UPDATE platform_artifacts SET content='\x00'`,
				`DELETE FROM platform_artifacts`,
				`DELETE FROM platform_runs`,
				`DELETE FROM platform_stacks`,
				`SELECT * FROM platform_worker_scopes`,
				`UPDATE platform_worker_scopes SET namespace='` + tt.other.Namespace + `'`,
				`INSERT INTO platform_worker_scopes(role_name,namespace) VALUES(SESSION_USER,'` + tt.other.Namespace + `')`,
				`SELECT * FROM platform_manifest_identity`,
			} {
				if _, err := tt.worker.db.ExecContext(ctx, statement); err == nil {
					t.Fatalf("worker accepted forbidden SQL: %s", statement)
				}
			}
			events, err := tt.worker.Audit(ctx, "")
			if err != nil || len(events) == 0 {
				t.Fatal("scoped audit unavailable", err)
			}
			workerEvent := false
			for _, event := range events {
				if event.StackID != tt.own.ID {
					t.Fatal("cross-namespace audit event disclosed", event.StackID)
				}
				workerEvent = workerEvent || event.Action == "worker.isolation-test"
			}
			if !workerEvent {
				t.Fatal("worker could not append through definer function")
			}
			events, err = tt.worker.Audit(ctx, tt.other.ID)
			if err != nil || len(events) != 0 {
				t.Fatal("cross-namespace audit query escaped RLS", err)
			}
		})
	}
	if err := owner.ConfigureWorkerRole(ctx, roleA, second.Namespace); !errors.Is(err, ErrConflict) {
		t.Fatal("worker role remapped to another namespace", err)
	}
	if err := owner.ConfigureWorkerRole(ctx, roleA, first.Namespace); err != nil {
		t.Fatal("idempotent worker role configuration failed", err)
	}
	if stacks, err := owner.Stacks(ctx); err != nil || len(stacks) != 2 {
		t.Fatal("API owner lost intended RLS bypass", err)
	}
}

func TestWorkerAuditDefinerIgnoresCallerNamespaceAndSearchPath(t *testing.T) {
	owner := testStore(t)
	ctx := context.Background()
	first, firstRun := isolationStack(t, owner, "tenant-a")
	second, secondRun := isolationStack(t, owner, "tenant-b")
	worker, role, schema := isolationWorker(t, owner, first.Namespace)
	qualified := platformSQLIdentifier(schema) + "."
	conn, err := worker.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var ownerName string
	if err := owner.db.QueryRowContext(ctx, `SELECT current_user`).Scan(&ownerName); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`SET ROLE ` + platformSQLIdentifier(ownerName),
		`SET SESSION AUTHORIZATION ` + platformSQLIdentifier(ownerName),
		`CREATE TABLE ` + qualified + `forbidden(id text)`,
		`ALTER TABLE ` + qualified + `platform_stacks DISABLE ROW LEVEL SECURITY`,
		`ALTER FUNCTION ` + qualified + `platform_worker_namespace() OWNER TO ` + platformSQLIdentifier(role),
		`GRANT ` + platformSQLIdentifier(ownerName) + ` TO ` + platformSQLIdentifier(role),
	} {
		if _, err := conn.ExecContext(ctx, statement); err == nil {
			t.Fatalf("worker escalated database authority: %s", statement)
		}
	}
	if _, err := conn.ExecContext(ctx, `SET infrakube.namespace='tenant-b';
SET app.namespace='tenant-b';
CREATE TEMP TABLE platform_worker_scopes(role_name text,namespace text);
INSERT INTO platform_worker_scopes VALUES(SESSION_USER,'tenant-b');`); err != nil {
		t.Fatal("prepare hostile session settings:", err)
	}
	if _, err := conn.ExecContext(ctx, `SELECT set_config('search_path',$1,false)`, "pg_temp,"+platformSQLIdentifier(schema)+",pg_catalog"); err != nil {
		t.Fatal(err)
	}
	var actual string
	if err := conn.QueryRowContext(ctx, `SELECT `+qualified+`platform_worker_namespace()`).Scan(&actual); err != nil || actual != first.Namespace {
		t.Fatal("caller settings changed session-bound namespace", actual, err)
	}
	var visible int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM `+qualified+`platform_stacks`).Scan(&visible); err != nil || visible != 1 {
		t.Fatal("hostile search path changed RLS visibility", visible, err)
	}
	if _, err := conn.ExecContext(ctx, `SET row_security=off`); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM `+qualified+`platform_stacks`).Scan(&visible); err == nil {
		t.Fatal("worker disabled RLS with a session setting")
	}
	if _, err := conn.ExecContext(ctx, `SET row_security=on`); err != nil {
		t.Fatal(err)
	}
	for _, event := range []Audit{
		{Actor: "worker", Action: "forbidden", StackID: second.ID, RunID: secondRun.ID},
		{Actor: "worker", Action: "forbidden", StackID: first.ID, RunID: secondRun.ID},
		{Actor: "worker", Action: "forbidden"},
	} {
		body, _ := json.Marshal(event)
		if _, err := conn.ExecContext(ctx, `SELECT `+qualified+`platform_append_audit($1)`, string(body)); err == nil {
			t.Fatal("worker appended an out-of-scope audit event")
		}
	}
	// Whitespace is intentional: the chain must hash the original JSON bytes,
	// not PostgreSQL's jsonb serialization or only the visible tenant's head.
	body := ` { "actor": "worker", "action": "worker.exact-body", "stackId": "` + first.ID +
		`", "runId": "` + firstRun.ID + `", "detail": "original bytes" } `
	if _, err := conn.ExecContext(ctx, `SELECT `+qualified+`platform_append_audit($1)`, body); err != nil {
		t.Fatal("scoped audit append failed with hostile search path", err)
	}
	var previous, actualHash string
	if err := owner.db.QueryRowContext(ctx, `SELECT previous_hash,hash FROM platform_audit ORDER BY sequence DESC LIMIT 1`).Scan(&previous, &actualHash); err != nil {
		t.Fatal(err)
	}
	if actualHash != digest([]byte(previous+body)) {
		t.Fatal("SQL audit chain did not hash the exact original body")
	}
	var originalUser, currentUser string
	if err := conn.QueryRowContext(ctx, `SELECT SESSION_USER,CURRENT_USER`).Scan(&originalUser, &currentUser); err != nil || originalUser != role || currentUser != role {
		t.Fatal("security definer leaked owner identity into worker session", err)
	}
}

func TestConfigureWorkerRoleRejectsUnsafeAuthority(t *testing.T) {
	owner := testStore(t)
	ctx := context.Background()
	for _, role := range []string{"", "role;DROP TABLE platform_stacks", "worker-role", "pg_read_all_data", strings.Repeat("a", 64)} {
		if err := owner.ConfigureWorkerRole(ctx, role, "tenant-a"); err == nil {
			t.Fatalf("invalid worker role accepted: %q", role)
		}
	}
	for _, namespace := range []string{"", "*", "tenant_a", "tenant-a;SELECT", strings.Repeat("a", 64)} {
		if err := owner.ConfigureWorkerRole(ctx, "otherwise_valid_role", namespace); err == nil {
			t.Fatalf("invalid worker namespace accepted: %q", namespace)
		}
	}
	if err := owner.ConfigureWorkerRole(ctx, "missing_"+strings.ReplaceAll(newID("role"), "-", "_"), "tenant-a"); err == nil {
		t.Fatal("missing worker role accepted")
	}
	worker, role, _ := isolationWorker(t, owner, "tenant-a")
	if err := worker.ConfigureWorkerRole(ctx, role, "tenant-b"); err == nil {
		t.Fatal("worker reconfigured its own scope")
	}
	if _, err := owner.db.ExecContext(ctx, `ALTER ROLE `+platformSQLIdentifier(role)+` BYPASSRLS`); err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureWorkerRole(ctx, role, "tenant-a"); err == nil {
		t.Fatal("BYPASSRLS worker role accepted")
	}
	if _, err := owner.db.ExecContext(ctx, `ALTER ROLE `+platformSQLIdentifier(role)+` NOBYPASSRLS`); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.db.ExecContext(ctx, `GRANT pg_read_all_data TO `+platformSQLIdentifier(role)); err != nil {
		t.Fatal(err)
	}
	if err := owner.ConfigureWorkerRole(ctx, role, "tenant-a"); err == nil {
		t.Fatal("worker with inherited database authority accepted")
	}
}
