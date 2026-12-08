package platform

import (
	"reflect"
	"strings"
	"testing"
)

func TestPagePredicateScopesConjoinEveryDimension(t *testing.T) {
	predicate := pagePredicate{}
	predicate.equal("document->>'status'", "ready")
	predicate.scopes("document", []Scope{
		{Namespace: "ns-a", Team: "team-a", Environment: "production", Module: "redis"},
		{Namespace: "ns-b", Team: "team-b", Module: "postgres"},
	})
	want := "((document->>'namespace'=$2 AND document->>'team'=$3 AND document->>'environment'=$4 AND document->>'module'=$5) OR " +
		"(document->>'namespace'=$6 AND document->>'team'=$7 AND document->>'module'=$8))"
	if got := predicate.parts[1]; got != want {
		t.Fatalf("scope predicate weakened a boundary:\n%s\nwant:\n%s", got, want)
	}
	if want := []any{"ready", "ns-a", "team-a", "production", "redis", "ns-b", "team-b", "postgres"}; !reflect.DeepEqual(predicate.args, want) {
		t.Fatalf("scope arguments=%v, want %v", predicate.args, want)
	}
}

func TestPagePredicateScopesPreserveLegacyAndDenyEmpty(t *testing.T) {
	for _, tt := range []struct {
		name   string
		scopes []Scope
		sql    string
		args   []any
	}{
		{"nil denies", nil, "FALSE", nil},
		{"empty denies", []Scope{}, "FALSE", nil},
		{"legacy tenant", []Scope{{Namespace: "ns-a", Team: "team-a"}}, "((s.document->>'namespace'=$1 AND s.document->>'team'=$2))", []any{"ns-a", "team-a"}},
		{"wildcards are literal", []Scope{{Namespace: "ns-a", Team: "team-a", Environment: "*", Module: "*"}},
			"((s.document->>'namespace'=$1 AND s.document->>'team'=$2 AND s.document->>'environment'=$3 AND s.document->>'module'=$4))",
			[]any{"ns-a", "team-a", "*", "*"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			predicate := pagePredicate{}
			predicate.scopes("s.document", tt.scopes)
			if !reflect.DeepEqual(predicate.parts, []string{tt.sql}) || !reflect.DeepEqual(predicate.args, tt.args) {
				t.Fatalf("predicate=%v args=%v, want %s %v", predicate.parts, predicate.args, tt.sql, tt.args)
			}
		})
	}
}

func TestAuditPagePredicateGlobalVisibilityCannotBroadenFilters(t *testing.T) {
	scopes := []Scope{{Namespace: "ns-a", Team: "team-a", Environment: "production", Module: "redis"}}
	query := PageQuery{StackID: "stack-a", Action: "settings.update", Actor: "alice", Search: "changed"}
	for _, global := range []bool{false, true} {
		predicate := auditPagePredicate(query, scopes, global)
		scope := "((s.document->>'namespace'=$1 AND s.document->>'team'=$2 AND s.document->>'environment'=$3 AND s.document->>'module'=$4))"
		if global {
			scope = "(" + scope + " OR (coalesce(a.document->>'stackId','')=''))"
		}
		want := []string{
			scope, "a.document->>'stackId'=$5", "a.document->>'action'=$6", "a.document->>'actor'=$7",
			"strpos(lower(concat_ws(' ',a.document->>'action',a.document->>'actor',a.document->>'stackId',a.document->>'runId',a.document->>'detail')),lower($8))>0",
		}
		if !reflect.DeepEqual(predicate.parts, want) {
			t.Fatalf("global=%v predicates=%v, want %v", global, predicate.parts, want)
		}
		if want := []any{"ns-a", "team-a", "production", "redis", "stack-a", "settings.update", "alice", "changed"}; !reflect.DeepEqual(predicate.args, want) {
			t.Fatalf("global=%v args=%v, want %v", global, predicate.args, want)
		}
	}
	denied := auditPagePredicate(PageQuery{}, nil, false)
	if !reflect.DeepEqual(denied.parts, []string{"FALSE"}) {
		t.Fatal("no scoped or global grant exposed audit records")
	}
	globalOnly := auditPagePredicate(PageQuery{}, nil, true)
	if !reflect.DeepEqual(globalOnly.parts, []string{"(FALSE OR (coalesce(a.document->>'stackId','')=''))"}) {
		t.Fatal("global access without scopes exposed tenant audit records")
	}
	if strings.Contains(globalOnly.parts[0], "IS NULL") {
		t.Fatal("orphaned stack audit records were treated as global")
	}
}
