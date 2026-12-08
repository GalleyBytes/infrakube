package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/galleybytes/infrakube/pkg/platform"
)

func tuiKey(u *terminalUI, key string) tea.Cmd {
	keys := map[string]tea.KeyType{
		"enter": tea.KeyEnter, "esc": tea.KeyEsc, "tab": tea.KeyTab,
		"shift+tab": tea.KeyShiftTab, "down": tea.KeyDown, "up": tea.KeyUp,
		"pgdown": tea.KeyPgDown, "pgup": tea.KeyPgUp, "left": tea.KeyLeft, "right": tea.KeyRight,
		"home": tea.KeyHome, "end": tea.KeyEnd,
		"ctrl+c": tea.KeyCtrlC, "ctrl+z": tea.KeyCtrlZ,
	}
	msg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	if kind, ok := keys[key]; ok {
		msg = tea.KeyMsg{Type: kind}
	}
	_, cmd := u.Update(msg)
	return cmd
}

func tuiTestModel(t *testing.T, handler http.HandlerFunc) *terminalUI {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer private-test-token" {
			t.Error("missing real bearer transport")
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	c, err := newClient(server.URL, "private-test-token", true)
	if err != nil {
		t.Fatal(err)
	}
	u := newTerminalUI(context.Background(), c)
	u.subject, u.username = "reviewer", "Reviewer"
	return u
}

func tuiReviewModel() *terminalUI {
	u := newTerminalUI(context.Background(), nil)
	u.screen, u.subject, u.operate = "stack", "reviewer", true
	u.stack = &platform.Stack{ID: "cache", Name: "Cache"}
	u.run = &platform.Run{
		ID: "plan-1", Kind: "plan", Status: "AwaitingApproval", RequestedBy: "operator",
		PlanDigest:   strings.Repeat("a", 64),
		Capabilities: &platform.RunCapabilities{Approve: true, Deny: true},
	}
	u.latestRun = u.run.ID
	return u
}

func TestTUIPaginatedScopedSearchAndHistory(t *testing.T) {
	var paths []string
	u := tuiTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/v1/stacks":
			query := r.URL.Query()
			if query.Get("limit") != "25" || query.Get("offset") != "25" ||
				query.Get("team") != "payments" || query.Get("environment") != "prod" || query.Get("search") != "cache & store" {
				t.Errorf("unexpected query %v", query)
			}
			fmt.Fprint(w, `{"items":[{"id":"cache","name":"Cache"}],"total":51,"hasMore":true}`)
		case "/api/v1/stacks/cache":
			fmt.Fprint(w, `{"id":"cache","name":"Cache","capabilities":{"operate":true}}`)
		case "/api/v1/stacks/cache/runs":
			if r.URL.Query().Get("offset") != "25" || r.URL.Query().Get("kind") != "drift" {
				t.Errorf("wrong history query %s", r.URL)
			}
			fmt.Fprint(w, `{"items":[{"id":"old","createdAt":"2026-01-01T00:00:00Z"}],"total":26,"latestRun":"new"}`)
		case "/api/v1/runs/old":
			fmt.Fprint(w, `{"id":"old","kind":"drift","status":"Succeeded"}`)
		case "/api/v1/runs/old/logs":
			fmt.Fprint(w, `{"lines":["actual worker evidence"]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	u.setQuery("team:payments env:prod cache & store")
	u.pageOffset = 25
	u.Update(u.reload()())
	if u.total != 51 || !u.hasMore || u.busy || len(u.stacks) != 1 {
		t.Fatalf("page not loaded: %#v", u)
	}
	u.stack, u.screen = &u.stacks[0], "stack"
	u.kind, u.runPage, u.tab = "drift", 25, "logs"
	u.Update(u.reload()())
	if u.isLatest() || u.pinnedRun != "old" || u.tab != "logs" || len(u.lines) != 1 {
		t.Fatal("historical selection, active tab or evidence lost")
	}
	u.tab = "source"
	u.Update(u.reload()())
	if u.source != nil || u.tab != "run" || len(paths) != 8 {
		t.Fatal("historical source must fall back to run evidence without fetching live source or unused logs")
	}
	view := ansi.Strip(u.View())
	if strings.Contains(view, "CURRENT SOURCE OWNERSHIP") || strings.Contains(view, "CURRENT DESIRED MANIFEST") ||
		strings.Contains(view, "s source") || !strings.Contains(view, "HISTORICAL / READ ONLY") {
		t.Fatal("historical views must contain only run-scoped tabs and evidence")
	}
}

func TestTUIHistoryHidesLiveTabsDuringNavigation(t *testing.T) {
	for _, tab := range []string{"context", "source"} {
		t.Run(tab, func(t *testing.T) {
			u := tuiReviewModel()
			u.tab = tab
			current := *u.run
			old := platform.Run{ID: "old", Status: "Succeeded"}
			u.runs = []platform.Run{current, old}
			u.source = &platform.StackSource{Manifest: platform.SourceManifest{Content: "live-source-marker"}}
			u.rebuildContent()
			if u.stepRun(true) == nil || u.tab != "run" || u.source != nil {
				t.Fatal("entering history must immediately leave live tabs and clear live source")
			}
			if strings.Contains(ansi.Strip(u.viewport.View()), "live-source-marker") {
				t.Fatal("live source remained visible while historical evidence was loading")
			}
			for _, key := range []string{"c", "s"} {
				if cmd := tuiKey(u, key); cmd != nil || u.tab != "run" {
					t.Fatal("live tab shortcut remained active while entering history")
				}
			}
			u.Update(tuiLoaded{sequence: u.sequence, data: &terminalUI{
				stack: u.stack, run: &old, runs: u.runs, latestRun: current.ID, runIndex: 1, subject: u.subject,
			}})
			for _, item := range u.palette() {
				if item.id == "tab:context" || item.id == "tab:source" {
					t.Fatal("history command palette offered live tabs")
				}
			}
			tuiKey(u, "L")
			u.Update(tuiLoaded{sequence: u.sequence, data: &terminalUI{
				stack: u.stack, run: &current, runs: u.runs, latestRun: current.ID, subject: u.subject,
			}})
			tuiKey(u, "c")
			if !u.isLatest() || u.tab != "context" || !u.tabAvailable("source") {
				t.Fatal("returning to latest must restore live tabs")
			}
		})
	}
}

func TestTUIRefreshLoadsOnlyVisibleEvidence(t *testing.T) {
	for _, historical := range []bool{false, true} {
		for _, tab := range []string{"context", "run", "changes", "logs", "source"} {
			t.Run(fmt.Sprintf("%s/history=%t", tab, historical), func(t *testing.T) {
				logs, sources, calls := 0, 0, 0
				u := tuiTestModel(t, func(w http.ResponseWriter, r *http.Request) {
					calls++
					switch r.URL.Path {
					case "/api/v1/stacks/cache":
						fmt.Fprint(w, `{"id":"cache","name":"Cache"}`)
					case "/api/v1/stacks/cache/runs":
						fmt.Fprint(w, `{"items":[{"id":"new","createdAt":"2026-02-01T00:00:00Z"},{"id":"old","createdAt":"2026-01-01T00:00:00Z"}],"latestRun":"new"}`)
					case "/api/v1/runs/new", "/api/v1/runs/old":
						fmt.Fprintf(w, `{"id":%q,"status":"Succeeded"}`, strings.TrimPrefix(r.URL.Path, "/api/v1/runs/"))
					case "/api/v1/runs/new/logs", "/api/v1/runs/old/logs":
						logs++
						fmt.Fprint(w, `{"lines":["worker evidence"]}`)
					case "/api/v1/stacks/cache/source":
						sources++
						fmt.Fprint(w, `{"summary":"Current desired configuration"}`)
					default:
						t.Errorf("unexpected request %s", r.URL)
						http.NotFound(w, r)
					}
				})
				u.screen, u.tab, u.stack = "stack", tab, &platform.Stack{ID: "cache"}
				if historical {
					u.pinnedRun = "old"
				}
				u.Update(u.reload()())
				wantLogs, wantSource := 0, 0
				if tab == "logs" {
					wantLogs = 1
				}
				if tab == "source" && !historical {
					wantSource = 1
				}
				if logs != wantLogs || sources != wantSource || calls != 3+wantLogs+wantSource || u.unavailable {
					t.Fatalf("unexpected evidence requests: logs=%d source=%d calls=%d error=%s", logs, sources, calls, u.message)
				}
				if historical && (tab == "context" || tab == "source") && u.tab != "run" {
					t.Fatal("refresh did not leave a tab that became unavailable in history")
				}
			})
		}
	}
}

func TestTUISearchCancellationAndStaleResults(t *testing.T) {
	u := newTerminalUI(context.Background(), nil)
	u.setQuery("team:payments cache")
	u.beginInput("search", u.query())
	u.input.SetValue("team:catalog search")
	tuiKey(u, "x")
	stale := u.searchSequence
	tuiKey(u, "left")
	if u.searchSequence != stale {
		t.Fatal("moving the input cursor must not restart search")
	}
	tuiKey(u, "right")
	if u.searchSequence != stale || u.mode != "search" || u.focus != "list" {
		t.Fatal("right arrow must move the input cursor, not workspace focus")
	}
	cmd := tuiKey(u, "esc")
	if cmd == nil || u.query() != "team:payments cache" || u.mode != "" {
		t.Fatal("cancel must restore original server query and reload")
	}
	if _, cmd := u.Update(tuiDebounce(stale)); cmd != nil {
		t.Fatal("canceled debounce reloaded")
	}
	u.Update(tuiLoaded{sequence: u.sequence - 1, data: &terminalUI{stacks: []platform.Stack{{Name: "obsolete"}}}})
	if len(u.stacks) != 0 {
		t.Fatal("stale navigation result accepted")
	}
	u.screen, u.tab = "stack", "logs"
	u.stack = &platform.Stack{ID: "cache"}
	u.lines = []string{"keep this", "other line"}
	u.logQuery = "keep"
	u.beginInput("logs", u.logQuery)
	u.input.SetValue("other")
	tuiKey(u, "x")
	tuiKey(u, "esc")
	if u.logQuery != "keep" || !strings.Contains(ansi.Strip(u.viewport.View()), "keep this") {
		t.Fatal("cancel did not restore log filter")
	}
}

func TestTUIConfirmedExactPlanOnly(t *testing.T) {
	posts := 0
	u := tuiTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		posts++
		if r.Method != "POST" || r.URL.Path != "/api/v1/runs/plan-1/approve" {
			t.Errorf("wrong mutation %s %s", r.Method, r.URL)
		}
		var body platform.DecisionRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body.PlanDigest != strings.Repeat("a", 64) || body.Reason != "reviewed" {
			t.Errorf("wrong exact plan request: %+v, %v", body, err)
		}
		fmt.Fprint(w, `{}`)
	})
	review := tuiReviewModel()
	u.stack, u.run, u.screen, u.latestRun, u.operate = review.stack, review.run, review.screen, review.latestRun, true
	if cmd := tuiKey(u, "a"); cmd != nil || u.action == nil || u.action.confirm || posts != 0 {
		t.Fatal("hotkey must only open a draft")
	}
	u.input.SetValue(" reviewed ")
	if cmd := tuiKey(u, "enter"); cmd != nil || !u.action.confirm || posts != 0 {
		t.Fatal("comment Enter must not submit")
	}
	cmd := tuiKey(u, "enter")
	if cmd == nil || !u.mutating || u.action != nil {
		t.Fatal("explicit confirmation did not produce mutation")
	}
	if again := tuiKey(u, "a"); again != nil || u.action != nil {
		t.Fatal("duplicate mutation opened while submitting")
	}
	msg := cmd().(tuiMutation)
	if msg.err != nil || posts != 1 {
		t.Fatalf("mutation failed: %v, posts=%d", msg.err, posts)
	}
}

func TestTUIRejectsUnsafeActions(t *testing.T) {
	tests := map[string]func(*terminalUI){
		"viewer":         func(u *terminalUI) { u.run.Capabilities.Approve = false },
		"history":        func(u *terminalUI) { u.latestRun = "different-plan" },
		"stale":          func(u *terminalUI) { u.unavailable = true },
		"loading":        func(u *terminalUI) { u.busy = true },
		"drift":          func(u *terminalUI) { u.run.Kind = "drift" },
		"invalid-digest": func(u *terminalUI) { u.run.PlanDigest = "invalid" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			u := tuiReviewModel()
			change(u)
			tuiKey(u, "a")
			if u.action != nil || u.message == "" {
				t.Fatal("unsafe approval draft allowed")
			}
		})
	}
	for _, field := range []string{"digest", "identity", "capability", "status", "stale"} {
		t.Run("changed-"+field, func(t *testing.T) {
			u := tuiReviewModel()
			tuiKey(u, "a")
			tuiKey(u, "enter")
			switch field {
			case "digest":
				u.run.PlanDigest = strings.Repeat("b", 64)
			case "identity":
				u.run.ID = "other"
			case "capability":
				u.run.Capabilities.Approve = false
			case "status":
				u.run.Status = "Succeeded"
			case "stale":
				u.unavailable = true
			}
			if cmd := tuiKey(u, "enter"); cmd != nil || u.action != nil || u.message == "" {
				t.Fatal("changed evidence submitted")
			}
		})
	}
	u := tuiReviewModel()
	u.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("a"), Paste: true})
	if u.action != nil {
		t.Fatal("pasted hotkey opened a decision")
	}
	tuiKey(u, "a")
	tuiKey(u, "enter")
	u.Update(tea.KeyMsg{Type: tea.KeyEnter, Paste: true})
	if u.action == nil || u.mutating {
		t.Fatal("pasted Enter confirmed decision")
	}
}

func TestTUIRunRequestsAndReviewRemainDistinct(t *testing.T) {
	for _, action := range []string{"plan", "drift", "request-review", "deny"} {
		t.Run(action, func(t *testing.T) {
			u := tuiTestModel(t, func(w http.ResponseWriter, r *http.Request) {
				path := "/api/v1/runs/plan-1/" + action
				if action == "plan" || action == "drift" {
					path = "/api/v1/stacks/cache/runs"
					var body platform.CreateRunRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Kind != action {
						t.Errorf("incorrect run request: %+v, %v", body, err)
					}
				} else {
					var body platform.DecisionRequest
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.PlanDigest != strings.Repeat("a", 64) {
						t.Errorf("incorrect saved-plan decision: %+v, %v", body, err)
					}
				}
				if r.Method != http.MethodPost || r.URL.Path != path {
					t.Errorf("incorrect action endpoint: %s %s", r.Method, r.URL)
				}
				fmt.Fprint(w, `{}`)
			})
			review := tuiReviewModel()
			u.screen, u.stack, u.run, u.latestRun, u.operate = review.screen, review.stack, review.run, review.latestRun, true
			u.run.RequestedBy = "kubernetes-manifest"
			u.run.Capabilities.RequestReview = true
			u.beginAction(action)
			if u.action == nil || tuiKey(u, "enter") != nil {
				t.Fatal("action must reach confirmation without posting")
			}
			cmd := tuiKey(u, "enter")
			if cmd == nil {
				t.Fatal("confirmed action missing")
			}
			if result := cmd().(tuiMutation); result.err != nil {
				t.Fatal(result.err)
			}
		})
	}
}

func TestTUIErrorRecoveryAndCanceledLoads(t *testing.T) {
	u := tuiReviewModel()
	u.Update(tuiLoaded{sequence: u.sequence, err: errors.New("authorization unavailable")})
	tuiKey(u, "a")
	if !u.unavailable || u.action != nil {
		t.Fatal("failed evidence load did not disable actions")
	}
	u.Update(tuiLoaded{sequence: u.sequence, data: tuiReviewModel()})
	if u.unavailable || u.message != "" {
		t.Fatal("successful retry did not clear stale state")
	}
	u.Update(tuiMutation{err: errors.New("timeout")})
	if !u.unavailable || !strings.Contains(u.message, "Outcome not confirmed") {
		t.Fatal("uncertain mutation did not require a refresh")
	}

	started, canceled := make(chan struct{}), make(chan struct{})
	v := tuiTestModel(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	})
	cmd, done := v.reload(), make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	<-started
	v.cancelLoad()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled UI request remained active")
	}
	v.Update(<-done)
}

func TestTUINavigationPaletteAndFilters(t *testing.T) {
	u := tuiReviewModel()
	u.stacks = []platform.Stack{{ID: "cache", Name: "Payments cache", Team: "payments"}}
	u.beginInput("palette", "pymcch")
	items := u.palette()
	if len(items) != 1 || items[0].id != "stack:0" {
		t.Fatalf("fuzzy stack jump did not match: %#v", items)
	}
	tuiKey(u, "esc")
	tuiKey(u, "C")
	if u.tab != "changes" {
		t.Fatal("changes shortcut failed")
	}
	tuiKey(u, "tab")
	if u.focus != "nav" {
		t.Fatal("Tab did not focus the visible workspace navigation")
	}
	tuiKey(u, "shift+tab")
	if u.focus != "list" {
		t.Fatal("reverse focus traversal failed")
	}
	u.run.Changes = []platform.Change{
		{Address: "module.cache.local_file.cache", Actions: []string{"create"}},
		{Address: "module.queue.local_file.queue", Actions: []string{"update"}},
	}
	u.resourceQuery = "queue"
	u.rebuildContent()
	if len(u.resources()) != 1 || !strings.Contains(ansi.Strip(u.viewport.View()), "module.queue") {
		t.Fatal("resource navigator filter ignored")
	}
	u.resourceQuery, u.resourceIndex = "", 1
	u.rebuildContent()
	tuiKey(u, "gg")
	if u.resourceIndex != 0 || !strings.Contains(ansi.Strip(u.viewport.View()), "module.cache") {
		t.Fatal("first-resource shortcut did not update selected evidence")
	}
	u.runs = make([]platform.Run, 25)
	u.runPage, u.runIndex = 25, 0
	u.stepRun(false)
	if u.runPage != 0 || u.runIndex != 24 || u.tab != "changes" {
		t.Fatal("cross-page newer navigation skipped runs or changed tab")
	}
	tuiKey(u, "gm")
	if u.screen != "modules" {
		t.Fatal("terminal-coalesced multi-key shortcut was ignored")
	}
	u.screen, u.selected = "fleet", 0
	u.source = &platform.StackSource{}
	u.openSelected()
	if u.source != nil {
		t.Fatal("opening a stack retained another stack's source")
	}
}

func TestTUIArrowsOnlyFocusVisiblePanes(t *testing.T) {
	for _, width := range []int{52, 80, 100, 144} {
		for _, screen := range []string{"fleet", "modules", "stack", "module"} {
			t.Run(fmt.Sprintf("%d/%s", width, screen), func(t *testing.T) {
				u := tuiReviewModel()
				u.width, u.screen, u.focus = width, screen, "list"
				u.stacks = []platform.Stack{{ID: "cache", Name: "Cache"}}
				u.modules = []platform.Module{{Name: "session-cache"}}
				u.message = "Keep this status"
				for _, key := range []string{"right", "right", "left", "right", "tab", "shift+tab"} {
					if key == "right" && u.focus == "nav" {
						tuiKey(u, "down")
					}
					expected := "list"
					if width >= 90 && (key == "left" || key == "tab") {
						expected = "nav"
					}
					if cmd := tuiKey(u, key); cmd != nil || u.focus != expected || u.screen != screen || u.message != "Keep this status" {
						t.Fatalf("%s opened an item, changed status, or focused an invisible pane: screen=%s focus=%s", key, u.screen, u.focus)
					}
				}
				if width >= 90 {
					tuiKey(u, "left")
					u.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
					if u.focus != "list" {
						t.Fatal("resizing retained focus on hidden navigation")
					}
					tuiKey(u, "tab")
					if u.focus != "list" {
						t.Fatal("Tab focused navigation hidden by resizing")
					}
				}
			})
		}
	}
}

func tuiChangesModel(count int) *terminalUI {
	u := tuiReviewModel()
	values := json.RawMessage(`{"values":[` + strings.Repeat(`"entry",`, 40) + `"detail-bottom-marker"]}`)
	for i := 0; i < count; i++ {
		u.run.Changes = append(u.run.Changes, platform.Change{
			Address: fmt.Sprintf("terraform_data.item_%03d", i), Actions: []string{"update"}, After: values,
		})
	}
	u.selectTab("changes")
	return u
}

func TestTUIWorkspaceSeparatesActionsFromShortcuts(t *testing.T) {
	u := tuiReviewModel()
	u.focus = "nav"
	navWidth, _, _, _ := u.sizes()
	rows := strings.Split(ansi.Strip(u.navigation(navWidth-4)), "\n")
	if rows[3] != strings.Repeat(lipgloss.NormalBorder().Top, navWidth-4) || strings.TrimSpace(rows[4]) != "SHORTCUTS" {
		t.Fatal("selectable Workspace actions are not separated from shortcut reference")
	}
	for i := 0; i < 30; i++ {
		tuiKey(u, "down")
	}
	if u.navIndex != 2 {
		t.Fatal("arrow navigation selected shortcut reference instead of stopping at the last action")
	}
	rows = strings.Split(ansi.Strip(u.navigation(navWidth-4)), "\n")
	if !strings.HasPrefix(rows[2], "> Keyboard") || strings.Contains(strings.Join(rows[3:], "\n"), "> ") {
		t.Fatal("shortcut reference was shown as a selectable action")
	}
	tuiKey(u, "enter")
	if u.mode != "help" {
		t.Fatal("last selectable Workspace action did not open the keyboard atlas")
	}
}

func TestTUIChangesDetailNavigation(t *testing.T) {
	for _, back := range []string{"esc", "b"} {
		for _, historical := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/historical=%t", back, historical), func(t *testing.T) {
				u := tuiChangesModel(3)
				if historical {
					u.latestRun = "newer-plan"
				}
				u.message = "Keep this status"
				tuiKey(u, "down")
				if u.resourceIndex != 1 || !strings.Contains(ansi.Strip(u.View()), "RESOURCE DETAIL / PREVIEW") {
					t.Fatal("resource selection did not show a separated detail preview")
				}
				tuiKey(u, "right")
				if u.focus != "list" {
					t.Fatal("Right must not act as Enter")
				}
				if cmd := tuiKey(u, "enter"); cmd != nil || u.focus != "detail" || u.message != "Keep this status" {
					t.Fatal("Enter did not focus the resource detail without side effects")
				}
				if !strings.Contains(ansi.Strip(u.View()), "RESOURCE DETAIL / ACTIVE") {
					t.Fatal("focused detail is not visibly identified")
				}
				for _, key := range []string{"down", "j"} {
					before := u.viewport.YOffset
					tuiKey(u, key)
					if u.resourceIndex != 1 || u.viewport.YOffset <= before {
						t.Fatalf("%s changed resource selection instead of scrolling detail", key)
					}
				}
				tuiKey(u, "up")
				tuiKey(u, "k")
				if u.viewport.YOffset != 0 || u.resourceIndex != 1 {
					t.Fatal("Up and k did not scroll the same selected detail back to its start")
				}
				tuiKey(u, "end")
				if u.viewport.YOffset == 0 || u.resourceIndex != 1 || !strings.Contains(ansi.Strip(u.View()), "detail-bottom-marker") {
					t.Fatal("the end of the selected resource detail is clipped or changed selection")
				}
				tuiKey(u, "gg")
				if u.viewport.YOffset != 0 || u.resourceIndex != 1 {
					t.Fatal("gg changed the resource instead of scrolling detail to the top")
				}
				tuiKey(u, "pgdown")
				if u.viewport.YOffset == 0 || u.resourceIndex != 1 {
					t.Fatal("Page Down no longer scrolls the selected detail")
				}
				if cmd := tuiKey(u, back); cmd != nil || u.screen != "stack" || u.focus != "list" || u.resourceIndex != 1 {
					t.Fatalf("%s left the stack instead of returning to resource selection", back)
				}
				tuiKey(u, "down")
				if u.resourceIndex != 2 || u.viewport.YOffset != 0 || !strings.Contains(ansi.Strip(u.viewport.View()), "terraform_data.item_002") {
					t.Fatal("resource selection did not resume after leaving detail")
				}
			})
		}
	}
}

func TestTUIChangesDetailResponsive(t *testing.T) {
	for _, size := range [][2]int{{52, 18}, {80, 24}, {100, 30}, {144, 40}, {200, 50}} {
		for _, count := range []int{0, 1, 2, 8, 90} {
			t.Run(fmt.Sprintf("%dx%d/%d", size[0], size[1], count), func(t *testing.T) {
				u := tuiChangesModel(count)
				u.width, u.height = size[0], size[1]
				u.resourceIndex = max(0, count-1)
				u.rebuildContent()
				for _, key := range []string{"right", "enter"} {
					tuiKey(u, key)
					view := ansi.Strip(u.View())
					if count > 0 && !strings.Contains(view, fmt.Sprintf("terraform_data.item_%03d", count-1)) {
						t.Fatal("selected resource scrolled outside the visible resource list")
					}
					if key == "enter" && (u.focus == "detail") != (count > 0) {
						t.Fatal("detail focus did not respect whether a resource exists")
					}
					rows := strings.Split(view, "\n")
					border := lipgloss.NormalBorder()
					if len(rows) != size[1] || strings.Count(view, border.TopLeft) != strings.Count(view, border.BottomLeft) {
						t.Fatal("resource detail panel is clipped or overflowed terminal height")
					}
					for _, row := range rows {
						if lipgloss.Width(row) > size[0] {
							t.Fatal("resource detail panel overflowed terminal width")
						}
					}
					hint := "Enter to inspect selected resource"
					if count == 0 {
						hint = "No resource selected"
					} else if u.focus == "detail" {
						hint = "Up/Down scroll | Esc/b resources"
					}
					if !strings.Contains(view, hint) {
						t.Fatal("resource detail controls were clipped")
					}
				}
			})
		}
	}
	for _, size := range [][2]int{{52, 18}, {80, 24}} {
		u := tuiChangesModel(8)
		u.width, u.height, u.resourceIndex = size[0], size[1], 7
		u.rebuildContent()
		tuiKey(u, "enter")
		seen := false
		for i := 0; i < 100; i++ {
			seen = seen || strings.Contains(ansi.Strip(u.View()), "detail-bottom-marker")
			tuiKey(u, "down")
		}
		if !seen || u.resourceIndex != 7 {
			t.Fatal("Up/Down could not reach all selected detail content in a small terminal")
		}
	}
}

func TestTUIChangesDetailRefreshAndFocus(t *testing.T) {
	u := tuiChangesModel(3)
	tuiKey(u, "down")
	tuiKey(u, "enter")
	tuiKey(u, "down")
	data, run := *u, *u.run
	run.Changes = []platform.Change{run.Changes[1], run.Changes[0], run.Changes[2]}
	data.run = &run
	u.Update(tuiLoaded{sequence: u.sequence, data: &data})
	if u.focus != "detail" || u.resourceIndex != 0 || u.viewport.YOffset == 0 {
		t.Fatal("refresh lost selected resource identity or detail scroll position")
	}
	u.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if u.focus != "detail" {
		t.Fatal("resizing a visible detail panel moved focus to its resource list")
	}
	tuiKey(u, "shift+tab")
	if u.focus != "list" {
		t.Fatal("reverse Tab did not return to the visible resource list")
	}
	tuiKey(u, "tab")
	if u.focus != "detail" {
		t.Fatal("Tab did not focus the visible detail panel")
	}
	u.beginInput("resources", "")
	u.input.SetValue("no-matching-resource")
	tuiKey(u, "x")
	tuiKey(u, "enter")
	if u.focus != "list" || len(u.resources()) != 0 {
		t.Fatal("filtering left focus in a detail panel with no resource")
	}
	tuiKey(u, "enter")
	if u.focus != "list" {
		t.Fatal("an empty resource list entered detail")
	}
	u.resourceQuery = ""
	u.rebuildContent()
	tuiKey(u, "enter")
	data = *u
	nextRun := *u.run
	nextRun.ID = "different-plan"
	data.run = &nextRun
	u.Update(tuiLoaded{sequence: u.sequence, data: &data})
	if u.focus != "list" {
		t.Fatal("refresh silently kept detail focus on a different run")
	}
	u.screen = "module"
	if cmd := tuiKey(u, "enter"); cmd != nil || u.focus != "list" {
		t.Fatal("Enter in documentation introduced a detail mode")
	}
}

func TestTUIRefreshIsBottomRight(t *testing.T) {
	const stamp = "refreshed 23:52:49"
	for _, size := range [][2]int{{52, 18}, {80, 24}, {100, 30}, {144, 40}, {200, 50}} {
		for _, screen := range []string{"fleet", "modules", "stack", "module"} {
			for _, state := range []string{"live", "busy", "mutating", "error", "search", "quit"} {
				t.Run(fmt.Sprintf("%dx%d/%s/%s", size[0], size[1], screen, state), func(t *testing.T) {
					u := tuiReviewModel()
					u.width, u.height, u.screen = size[0], size[1], screen
					u.lastRefresh = time.Date(2026, time.December, 4, 23, 52, 49, 0, time.Local)
					switch state {
					case "busy":
						u.busy = true
					case "mutating":
						u.mutating = true
					case "error":
						u.unavailable, u.message = true, strings.Repeat("Long error status ", 20)
					case "search":
						u.beginInput("search", "cache")
					case "quit":
						tuiKey(u, "ctrl+c")
					}
					view := ansi.Strip(u.View())
					rows := strings.Split(view, "\n")
					if len(rows) != size[1] {
						t.Fatalf("footer is not on the bottom row: got %d rows, want %d", len(rows), size[1])
					}
					footer := rows[len(rows)-1]
					if !strings.HasSuffix(footer, stamp) || lipgloss.Width(footer) != size[0] {
						t.Fatal("last successful refresh time is not aligned to the bottom-right corner")
					}
					if !strings.Contains(footer, ":q Enter quit") || !strings.Contains(footer, "? help") {
						t.Fatal("refresh time crowded out help or quit instructions")
					}
					if strings.Count(view, stamp) != 1 || strings.Contains(view, "Tab focus:") {
						t.Fatal("refresh or internal focus metadata remained in the status line")
					}
				})
			}
		}
	}
	u := tuiReviewModel()
	if strings.Contains(ansi.Strip(u.View()), "refreshed ") {
		t.Fatal("a client without successful data displayed a refresh timestamp")
	}
}

func TestTUIResponsiveSafeRendering(t *testing.T) {
	for _, size := range [][2]int{{20, 6}, {52, 18}, {80, 24}, {100, 30}, {144, 40}, {200, 50}} {
		for _, mode := range []string{"", "help", "palette", "action", "search"} {
			t.Run(fmt.Sprintf("%dx%d/%s", size[0], size[1], mode), func(t *testing.T) {
				c, _ := newClient("https://infra.example.org", "private-test-token", false)
				u := tuiReviewModel()
				u.c, u.width, u.height = c, size[0], size[1]
				poison := "private-test-token\x1b[2J\x00\u2603"
				u.stack.Name, u.stack.Team = poison, poison
				u.run.Changes = []platform.Change{{Address: poison, Actions: []string{poison}, Before: json.RawMessage(`invalid`)}}
				u.beginAction("approve")
				u.mode = mode
				u.input.SetValue("cache")
				u.rebuildContent()
				for _, tab := range []string{"context", "run", "changes", "logs", "source"} {
					u.tab = tab
					u.rebuildContent()
					output := ansi.Strip(u.View())
					if strings.Contains(output, "private-test-token") || strings.ContainsAny(output, "\x00\x1b\u2603") {
						t.Fatalf("unsafe API output in %s", tab)
					}
					lines := strings.Split(output, "\n")
					if len(lines) > size[1] {
						t.Fatalf("%s has %d rows, maximum %d", tab, len(lines), size[1])
					}
					for _, line := range lines {
						if lipgloss.Width(line) > size[0] {
							t.Fatalf("%s has %d columns, maximum %d: %s", tab, lipgloss.Width(line), size[0], line)
						}

					}
				}
				if mode == "action" && size[0] >= 52 && size[1] >= 18 {
					u.action.confirm = true
					u.action.reason = strings.Repeat("long review ", 80)
					view := ansi.Strip(u.View())
					if !strings.Contains(view, "Enter CONFIRMS") || !strings.Contains(view, "Esc cancels") {
						t.Fatal("confirmation controls clipped")
					}
					tuiKey(u, "pgdown")
					if !strings.Contains(ansi.Strip(u.View()), "Enter CONFIRMS") {
						t.Fatal("scrolling hid confirmation controls")
					}
				}
			})
		}
	}
}

func TestTUIGuardedQuit(t *testing.T) {
	for _, mode := range []string{"", "help", "search", "palette", "action"} {
		t.Run(mode, func(t *testing.T) {
			u := tuiReviewModel()
			u.beginAction("approve")
			u.mode = mode
			if cmd := tuiKey(u, "ctrl+c"); cmd == nil || !u.quitArmed() {
				t.Fatal("first Ctrl-C must arm quitting, not exit")
			}
			if !strings.Contains(ansi.Strip(u.View()), "Press Ctrl-C again") {
				t.Fatal("quit notice missing")
			}
			cmd := tuiKey(u, "ctrl+c")
			if cmd == nil {
				t.Fatal("second consecutive Ctrl-C must exit")
			}
			if _, ok := cmd().(tea.QuitMsg); !ok {
				t.Fatal("second Ctrl-C did not produce quit")
			}
			if u.mutating {
				t.Fatal("quitting submitted a decision")
			}
		})
	}
	u := tuiReviewModel()
	for _, key := range []string{"q", "ctrl+z"} {
		if cmd := tuiKey(u, key); cmd != nil {
			t.Fatalf("single %s must not quit", key)
		}
	}
	tuiKey(u, "ctrl+c")
	tuiKey(u, "j")
	if u.quitArmed() {
		t.Fatal("intervening key did not disarm quit")
	}
	old := time.Now().Add(-2 * tuiQuitInterval)
	u.quitPressed = old
	tuiKey(u, "ctrl+c")
	current := u.quitPressed
	if !current.After(old) {
		t.Fatal("expired Ctrl-C sequence did not restart")
	}
	u.Update(tuiQuitTimeout(old))
	if !u.quitArmed() {
		t.Fatal("obsolete timeout disarmed a new quit sequence")
	}
	u.Update(tuiQuitTimeout(current))
	if u.quitArmed() {
		t.Fatal("quit timeout did not disarm")
	}
	u.Update(tea.KeyMsg{Type: tea.KeyCtrlC, Paste: true})
	if u.quitArmed() {
		t.Fatal("pasted Ctrl-C armed quitting")
	}
	tuiKey(u, ":q")
	if u.mode != "palette" || u.input.Value() != "q" {
		t.Fatal(":q must wait for Enter")
	}
	if items := u.palette(); len(items) != 1 || items[0].id != "quit" {
		t.Fatal(":q must visibly select only the quit command")
	}
	cmd := tuiKey(u, "enter")
	if cmd == nil {
		t.Fatal(":q Enter did not quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal(":q Enter did not produce quit")
	}
}

func TestTUIMnemonicTabsPreserveFilters(t *testing.T) {
	u := tuiReviewModel()
	u.text, u.team, u.environment = "cache", "payments", "prod"
	for _, tab := range tuiTabs {
		tuiKey(u, tab.key)
		if u.tab != tab.name || u.text != "cache" || u.team != "payments" || u.environment != "prod" {
			t.Fatalf("%s did not select %s without clearing filters", tab.key, tab.name)
		}
		_, content := u.mainContent(48, 12)
		for _, label := range []string{"context", "run", "Changes", "logs", "source"} {
			if !strings.Contains(ansi.Strip(content), label) {
				t.Fatalf("mnemonic tab %s missing at minimum width", label)
			}
		}
	}
	tuiKey(u, "f")
	if u.text != "" || u.team != "" || u.environment != "" {
		t.Fatal("replacement clear-filter shortcut did not work")
	}
}

func TestTUIContinuousPanelBorders(t *testing.T) {
	border := lipgloss.NormalBorder()
	panel := ansi.Strip(tuiPanel("TITLE", "body", 24, 5, true))
	lines := strings.Split(panel, "\n")
	if len(lines) != 5 || !strings.HasPrefix(lines[0], border.TopLeft+border.Top) ||
		!strings.HasSuffix(lines[0], border.TopRight) || !strings.HasPrefix(lines[4], border.BottomLeft) ||
		!strings.HasSuffix(lines[4], border.BottomRight) {
		t.Fatal("panel is missing continuous corners and edges")
	}
	for i, line := range lines {
		if lipgloss.Width(line) != 24 {
			t.Fatal("box-drawing glyphs changed terminal geometry")
		}
		if i > 0 && i < 4 && (!strings.HasPrefix(line, border.Left) || !strings.HasSuffix(line, border.Right)) {
			t.Fatal("panel sides are not continuous")
		}
	}
}
