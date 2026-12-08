package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Scope struct {
	Namespace   string
	Team        string
	Environment string
	Module      string
}

type PageQuery struct {
	Limit, Offset                int
	Search, Team, Environment    string
	StackID, Action, Actor, Kind string
	Before                       *time.Time
}

type FleetFacets struct {
	Teams        []string `json:"teams"`
	Environments []string `json:"environments"`
}

type Page[T any] struct {
	Items     []T          `json:"items"`
	Total     int          `json:"total"`
	Limit     int          `json:"limit"`
	Offset    int          `json:"offset"`
	HasMore   bool         `json:"hasMore"`
	Facets    *FleetFacets `json:"facets,omitempty"`
	LatestRun string       `json:"latestRun,omitempty"`
}

func parsePage(values url.Values, allowed ...string) (PageQuery, bool, error) {
	query := PageQuery{Limit: 25}
	permitted := map[string]bool{"limit": true, "offset": true}
	for _, key := range allowed {
		permitted[key] = true
	}
	paged := false
	for key, entries := range values {
		if !permitted[key] || len(entries) != 1 {
			return query, false, errors.New("unknown or repeated collection query parameter")
		}
		if key != "stack" {
			paged = true
		}
	}
	for key, target := range map[string]*int{"limit": &query.Limit, "offset": &query.Offset} {
		if values.Has(key) {
			value, err := strconv.Atoi(values.Get(key))
			if err != nil {
				return query, paged, errors.New("limit and offset must be integers")
			}
			*target = value
		}
	}
	if query.Limit < 1 || query.Limit > 100 || query.Offset < 0 || query.Offset > 1_000_000 {
		return query, paged, errors.New("limit must be 1..100 and offset must be 0..1000000")
	}
	for key, target := range map[string]*string{
		"search": &query.Search, "team": &query.Team, "environment": &query.Environment,
		"stack": &query.StackID, "action": &query.Action, "actor": &query.Actor, "kind": &query.Kind,
	} {
		value := strings.TrimSpace(values.Get(key))
		if len(value) > 200 || strings.ContainsRune(value, 0) {
			return query, paged, errors.New("collection filters must not exceed 200 bytes or contain null characters")
		}
		*target = value
	}
	if query.Kind != "" && query.Kind != "plan" && query.Kind != "drift" {
		return query, paged, errors.New("run kind must be plan or drift")
	}
	if values.Has("before") {
		before, err := time.Parse(time.RFC3339Nano, values.Get("before"))
		if err != nil || before.Year() < 1 {
			return query, paged, errors.New("before must be an RFC3339 timestamp with a timezone")
		}
		query.Before = &before
	}
	return query, paged, nil
}

type pagePredicate struct {
	parts []string
	args  []any
}

func (p *pagePredicate) parameter(value any) string {
	p.args = append(p.args, value)
	return fmt.Sprintf("$%d", len(p.args))
}

func (p *pagePredicate) scopes(document string, scopes []Scope) {
	clauses := []string{}
	for _, scope := range scopes {
		clause := document + "->>'namespace'=" + p.parameter(scope.Namespace) +
			" AND " + document + "->>'team'=" + p.parameter(scope.Team)
		if scope.Environment != "" {
			clause += " AND " + document + "->>'environment'=" + p.parameter(scope.Environment)
		}
		if scope.Module != "" {
			clause += " AND " + document + "->>'module'=" + p.parameter(scope.Module)
		}
		clauses = append(clauses, "("+clause+")")
	}
	if len(clauses) == 0 {
		p.parts = append(p.parts, "FALSE")
	} else {
		p.parts = append(p.parts, "("+strings.Join(clauses, " OR ")+")")
	}
}

func (p *pagePredicate) equal(expression, value string) {
	if value != "" {
		p.parts = append(p.parts, expression+"="+p.parameter(value))
	}
}

func (p *pagePredicate) search(document, value string, fields ...string) {
	if value == "" {
		return
	}
	expressions := []string{}
	for _, field := range fields {
		expressions = append(expressions, document+"->>'"+field+"'")
	}
	p.parts = append(p.parts, "strpos(lower(concat_ws(' ',"+strings.Join(expressions, ",")+")),lower("+p.parameter(value)+"))>0")
}

func queryPage[T any](ctx context.Context, db *sql.DB, from, document, order string, predicate pagePredicate, query PageQuery) (Page[T], error) {
	out := Page[T]{Items: []T{}, Limit: query.Limit, Offset: query.Offset}
	// Legacy audit clients receive at most 500 entries. Public paged requests
	// are limited to 100 before reaching the store.
	if query.Limit < 1 || query.Limit > 500 || query.Offset < 0 || query.Offset > 1_000_000 {
		return out, errors.New("invalid bounded collection request")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	where := " WHERE " + strings.Join(predicate.parts, " AND ")
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+from+where, predicate.args...).Scan(&out.Total); err != nil {
		return out, err
	}
	args := append(predicate.args, query.Limit, query.Offset)
	rows, err := tx.QueryContext(ctx, "SELECT "+document+" FROM "+from+where+" ORDER BY "+order+
		fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var body []byte
		var item T
		if err = rows.Scan(&body); err == nil {
			err = json.Unmarshal(body, &item)
		}
		if err != nil {
			rows.Close()
			return out, err
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	out.HasMore = out.Offset+len(out.Items) < out.Total
	return out, tx.Commit()
}

func (s *Store) StackPage(ctx context.Context, query PageQuery, scopes []Scope) (Page[Stack], error) {
	predicate := pagePredicate{}
	predicate.scopes("document", scopes)
	predicate.equal("document->>'team'", query.Team)
	predicate.equal("document->>'environment'", query.Environment)
	predicate.search("document", query.Search, "name", "id", "namespace", "team", "environment", "account", "region", "module", "status")
	return queryPage[Stack](ctx, s.db, "platform_stacks", "document", "document->>'team',document->>'name',id", predicate, query)
}

func (s *Store) RunPage(ctx context.Context, stackID string, query PageQuery) (Page[Run], error) {
	predicate := pagePredicate{}
	predicate.parts = append(predicate.parts, "stack_id="+predicate.parameter(stackID))
	predicate.equal("document->>'kind'", query.Kind)
	latestWhere := strings.Join(predicate.parts, " AND ")
	latestArgs := append([]any(nil), predicate.args...)
	if query.Before != nil {
		predicate.parts = append(predicate.parts, "created_at<="+predicate.parameter(*query.Before))
	}
	out, err := queryPage[Run](ctx, s.db, "platform_runs", "document", "created_at DESC,id DESC", predicate, query)
	if err != nil {
		return out, err
	}
	if query.Before == nil && query.Offset == 0 && len(out.Items) > 0 {
		out.LatestRun = out.Items[0].ID
		return out, nil
	}
	err = s.db.QueryRowContext(ctx, "SELECT id FROM platform_runs WHERE "+latestWhere+" ORDER BY created_at DESC,id DESC LIMIT 1", latestArgs...).Scan(&out.LatestRun)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return out, err
}

func auditPagePredicate(query PageQuery, scopes []Scope, includeGlobal bool) pagePredicate {
	predicate := pagePredicate{}
	predicate.scopes("s.document", scopes)
	if includeGlobal {
		predicate.parts[0] = "(" + predicate.parts[0] + " OR (coalesce(a.document->>'stackId','')=''))"
	}
	predicate.equal("a.document->>'stackId'", query.StackID)
	predicate.equal("a.document->>'action'", query.Action)
	predicate.equal("a.document->>'actor'", query.Actor)
	predicate.search("a.document", query.Search, "action", "actor", "stackId", "runId", "detail")
	return predicate
}

func (s *Store) AuditPage(ctx context.Context, query PageQuery, scopes []Scope, includeGlobal ...bool) (Page[Audit], error) {
	global := len(includeGlobal) == 1 && includeGlobal[0]
	predicate := auditPagePredicate(query, scopes, global)
	join := "JOIN"
	if global {
		join = "LEFT JOIN"
	}
	return queryPage[Audit](ctx, s.db, "platform_audit a "+join+" platform_stacks s ON s.id=(a.document->>'stackId')",
		"a.document || jsonb_build_object('sequence',a.sequence)", "a.sequence DESC", predicate, query)
}
