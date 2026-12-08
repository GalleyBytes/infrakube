package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/galleybytes/infrakube/pkg/platform"
)

func TestTUIResourcePlanHumanReadableDiff(t *testing.T) {
	tests := []struct {
		name, address, before, after string
		actions                      []string
		want, absent                 []string
	}{
		{
			name: "nested provider blocks", address: "kubernetes_deployment_v1.cache", actions: []string{"update"},
			before: `{"metadata":[{"name":"cache","labels":{"app":"cache"}}],"spec":[{"replicas":1,"template":[{"spec":[{"container":[{"name":"cache","image":"redis:7.2"}]}]}]}]}`,
			after:  `{"metadata":[{"name":"cache","labels":{"app":"cache"}}],"spec":[{"replicas":3,"template":[{"spec":[{"container":[{"name":"cache","image":"redis:7.4"}]}]}]}]}`,
			want:   []string{`~ resource "kubernetes_deployment_v1" "cache" {`, "~ replicas = 1 -> 3", `~ image = "redis:7.2" -> "redis:7.4"`, "unchanged attributes hidden"},
			absent: []string{"metadata =", "BEFORE /", `"replicas":`},
		},
		{
			name: "create", address: "terraform_data.cache", actions: []string{"create"},
			before: "null", after: `{"name":"cache","config":{"enabled":true}}`,
			want: []string{"will be created", `+ resource "terraform_data" "cache" {`, `+ name = "cache"`, "+ enabled = true"},
		},
		{
			name: "destroy", address: "terraform_data.cache", actions: []string{"delete"},
			before: `{"name":"cache","count":1}`, after: "null",
			want: []string{"will be destroyed", `- resource "terraform_data" "cache" {`, `- name = "cache"`},
		},
		{
			name: "destroy before replace", address: "terraform_data.cache", actions: []string{"delete", "create"},
			before: `{"id":"old"}`, after: `{"id":"new"}`,
			want: []string{"must be replaced (destroy, then create)", `-/+ resource "terraform_data" "cache" {`, `~ id = "old" -> "new"`},
		},
		{
			name: "create before replace", address: "terraform_data.cache", actions: []string{"create", "delete"},
			before: `{"id":"old"}`, after: `{"id":"new"}`,
			want: []string{"must be replaced (create, then destroy)", `+/- resource "terraform_data" "cache" {`},
		},
		{
			name: "indexed nested module data", address: `module.lookup["key.with.dot"].module.nested[0].data.aws_ami.latest["linux"]`, actions: []string{"read"},
			after: `{"id":null}`, want: []string{`<= data "aws_ami" "latest" {`, "will be read", "<= id = null"},
			absent: []string{`resource "module"`},
		},
		{
			name: "module named data", address: "module.data.aws_instance.cache", actions: []string{"update"},
			before: `{"size":1}`, after: `{"size":2}`,
			want: []string{`~ resource "aws_instance" "cache" {`}, absent: []string{`data "aws_instance"`},
		},
		{
			name: "missing is not null or unknown", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"withheld":"old","explicit":null}`, after: `{"newlyPublished":"new","explicit":false}`,
			want:   []string{`~ withheld = "old" -> (not published)`, `~ newlyPublished = (not published) -> "new"`, "~ explicit = null -> false"},
			absent: []string{"known after apply", "-> null", "- withheld", "+ newlyPublished"},
		},
		{
			name: "large numbers preserve precision", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"generation":9007199254740993}`, after: `{"generation":9007199254740994}`,
			want: []string{"~ generation = 9007199254740993 -> 9007199254740994"},
		},
		{
			name: "list insertion", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"names":["a","b","c"]}`, after: `{"names":["a","x","b","c"]}`,
			want: []string{`+ "x"`, "unchanged elements hidden"}, absent: []string{`"b" ->`, `"a" ->`},
		},
		{
			name: "list removal", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"names":["a","b","c"]}`, after: `{"names":["a","c"]}`,
			want: []string{`- "b"`, "unchanged elements hidden"},
		},
		{
			name: "multiline configuration", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"config":"port: 80\nreplicas: 1\nEOT\n"}`, after: `{"config":"port: 80\nreplicas: 3\nEOT\n"}`,
			want:   []string{"~ config = <<-EOT_", "- replicas: 1", "+ replicas: 3", "unchanged lines hidden"},
			absent: []string{`\nreplicas`, `"port: 80"`},
		},
		{
			name: "collection type change", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"shape":{"old":1}}`, after: `{"shape":[1,2]}`,
			want: []string{"~ shape = (published value changes)", "- old = 1", "+ 1", "+ 2"}, absent: []string{`{"old":1}`},
		},
		{
			name: "withheld object", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"config":{"setting":"old"}}`, after: `{}`,
			want: []string{"after = (not published)"}, absent: []string{`- setting`, "-> null", "known after apply"},
		},
		{
			name: "no public changed fields", address: "terraform_data.cache", actions: []string{"update"},
			before: `{}`, after: `{}`, want: []string{"No changed attribute values in the published preview", "will be updated"},
			absent: []string{"No changes.", "known after apply"},
		},
		{
			name: "malformed evidence", address: "terraform_data.cache", actions: []string{"update"},
			before: `{"broken":`, after: `{}`, want: []string{"Invalid published JSON evidence"},
		},
		{
			name: "malformed resource values", address: "terraform_data.cache", actions: []string{"create"},
			after: `false`, want: []string{"not an attribute object"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			u := newTerminalUI(context.Background(), nil)
			change := platform.Change{Address: tt.address, Actions: tt.actions, Before: json.RawMessage(tt.before), After: json.RawMessage(tt.after)}
			raw := u.resourcePlan(change, 200)
			plain := strings.Join(strings.Fields(ansi.Strip(raw)), " ")
			for _, want := range tt.want {
				if !strings.Contains(plain, want) {
					t.Fatalf("plan is missing %q:\n%s", want, ansi.Strip(raw))
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(plain, absent) {
					t.Fatalf("plan incorrectly includes %q:\n%s", absent, ansi.Strip(raw))
				}
			}
		})
	}
}

func TestTUIResourcePlanSafeWrappingAndDepth(t *testing.T) {
	token := `private-"quoted"-value`
	c, _ := newClient("https://infra.example.org", token, false)
	u := newTerminalUI(context.Background(), c)
	raw, err := json.Marshal(map[string]any{
		"message": "prefix " + token + " suffix",
		"control": "\x1b[2J\x00" + strings.Repeat("long value ", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, width := range []int{44, 72, 100} {
		output := u.resourcePlan(platform.Change{Address: "terraform_data.cache", Actions: []string{"create"}, After: raw}, width)
		if strings.Contains(output, token) || strings.Contains(output, "\x1b[2J") || strings.Contains(output, `\"quoted\"`) {
			t.Fatal("plan exposed an escaped bearer token or terminal control")
		}
		for _, line := range strings.Split(output, "\n") {
			if lipgloss.Width(line) > width {
				t.Fatal("plan overflowed its bordered detail viewport")
			}
		}
	}
	deep := json.RawMessage(strings.Repeat(`{"nested":`, 40) + `"value"` + strings.Repeat("}", 40))
	output := u.resourcePlan(platform.Change{Address: "terraform_data.cache", Actions: []string{"create"}, After: deep}, 100)
	if !strings.Contains(output, "display depth limit") {
		t.Fatal("deep published values were not bounded with an explicit omission notice")
	}
}

func TestTUIPlanSummaryCountsReplacementAndFilters(t *testing.T) {
	u := tuiChangesModel(0)
	u.run.Changes = []platform.Change{
		{Address: "terraform_data.add", Actions: []string{"create"}},
		{Address: "terraform_data.update", Actions: []string{"update"}},
		{Address: "terraform_data.remove", Actions: []string{"delete"}},
		{Address: "terraform_data.replace", Actions: []string{"create", "delete"}},
		{Address: "data.fixture.read", Actions: []string{"read"}},
		{Address: "terraform_data.unchanged", Actions: []string{"no-op"}},
	}
	u.resourceQuery = "update"
	u.rebuildContent()
	plain := ansi.Strip(u.View())
	if !strings.Contains(plain, "Plan: 2 to add, 1 to change, 2 to destroy. 1 to read.") {
		t.Fatal("filtering changed the plan totals or replacement was counted as an in-place update")
	}
	if !strings.Contains(plain, "> ~ terraform_data.update") {
		t.Fatal("resource navigation did not use native plan action symbols")
	}
	for _, actions := range [][]string{nil, {"future-action"}, {"create", "update", "delete"}, {"forget"}} {
		symbol, _ := tuiPlanAction(actions)
		if symbol == "+" || symbol == "-" || symbol == "~" || symbol == "-/+" || symbol == "+/-" {
			t.Fatal("unrecognized or state-only actions were misrepresented as infrastructure mutations")
		}
	}
}
