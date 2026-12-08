package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/galleybytes/infrakube/pkg/platform"
)

func TestTUILoginClearsExpiredSessionWithoutRetryingActions(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			u := tuiReviewModel()
			u.stacks = []platform.Stack{{ID: "previous-private-stack"}}
			u.module = &platform.ModuleDetails{}
			u.lines = []string{"previous-private-log"}
			u.viewport.SetContent("previous-private-plan")
			u.Update(tuiLoaded{sequence: u.sequence, err: &apiError{status, "API 401 text is not an authentication signal"}})
			if status != http.StatusUnauthorized {
				if u.screen == "login" {
					t.Fatal("permission or service failure incorrectly triggered login")
				}
				return
			}
			if u.screen != "login" || u.stack != nil || u.run != nil || u.module != nil ||
				len(u.stacks) != 0 || len(u.lines) != 0 || u.subject != "" || u.operate {
				t.Fatal("expired identity left private inventory or action capabilities visible")
			}
			u.Update(tuiMutation{err: errors.New("old mutation reply"), authSequence: u.login.sequence - 1})
			if u.message != "" || u.screen != "login" {
				t.Fatal("previous-session mutation reply changed login state")
			}
			for _, key := range []string{"gs", "gm", "R", "p", "a", "s"} {
				tuiKey(u, key)
			}
			if u.screen != "login" || u.mutating {
				t.Fatal("unauthenticated navigation or mutation escaped the login screen")
			}
		})
	}
	u := tuiReviewModel()
	_, cmd := u.Update(tuiMutation{err: &apiError{http.StatusUnauthorized, "expired"}})
	if cmd != nil || u.screen != "login" || !strings.Contains(u.login.notice, "not retried") {
		t.Fatal("expired mutation must request sign-in without retrying")
	}
}

func TestTUIDeviceSignInVerifiesAndPersists(t *testing.T) {
	for _, reject := range []bool{false, true} {
		t.Run(fmt.Sprintf("platform-rejects=%v", reject), func(t *testing.T) {
			var issuer, token string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/realm/.well-known/openid-configuration":
					if r.Header.Get("Authorization") != "" {
						t.Error("API bearer token leaked to issuer")
					}
					_ = json.NewEncoder(w).Encode(discoveryDocument{issuer, issuer + "/device", issuer + "/token"})
				case "/realm/device":
					_ = json.NewEncoder(w).Encode(deviceAuthorization{
						DeviceCode: "private-device-code", UserCode: "PUBLIC-CODE",
						VerificationURI: issuer + "/verify", ExpiresIn: 60, Interval: 1,
					})
				case "/realm/token":
					_ = json.NewEncoder(w).Encode(deviceTokens{IDToken: token})
				case "/api/v1/me":
					if r.Header.Get("Authorization") != "Bearer "+token {
						t.Error("platform did not receive the new ID token")
					}
					if reject {
						w.WriteHeader(http.StatusUnauthorized)
						fmt.Fprint(w, `{"error":"signature rejected"}`)
					} else {
						fmt.Fprint(w, `{"subject":"reviewer","username":"Reviewer"}`)
					}
				default:
					t.Errorf("unexpected login request %s", r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			issuer, token = server.URL+"/realm", testIDToken(server.URL+"/realm", "infrakube")
			c, _ := newClient(server.URL, "", true)
			u := newTerminalUI(context.Background(), c)
			path := filepath.Join(t.TempDir(), "client", "token")
			u.login.options = options{config: path, allowHTTP: true}
			u.login.issuer, u.login.clientID = issuer, "infrakube"
			u.Init()
			if u.screen != "login" {
				t.Fatal("missing token did not open login")
			}
			cmd := tuiKey(u, "enter")
			batch, ok := cmd().(tea.BatchMsg)
			if !ok {
				t.Fatal("login did not start asynchronous device flow")
			}
			messages := make(chan tea.Msg, len(batch))
			for _, command := range batch {
				go func(command tea.Cmd) { messages <- command() }(command)
			}
			defer u.login.cancel()
			publicCode := false
			for range batch {
				select {
				case message := <-messages:
					if code, ok := message.(tuiLoginCode); ok {
						publicCode = code.code == "PUBLIC-CODE"
						u.Update(message)
						view := ansi.Strip(u.View())
						if !strings.Contains(view, "PUBLIC-CODE") || strings.Contains(view, token) ||
							strings.Contains(view, "private-device-code") {
							t.Fatal("login instructions omitted public code or exposed private credentials")
						}
					} else {
						u.Update(message)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("device sign-in did not finish")
				}
			}
			if !publicCode {
				t.Fatal("public device instructions never reached the UI")
			}
			if reject {
				if u.screen != "login" || u.login.failure == "" {
					t.Fatal("rejected platform signature did not fail sign-in")
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("platform-rejected token was persisted")
				}
				return
			}
			saved, err := readToken(path)
			if err != nil || saved != token || u.c.token != token || u.subject != "reviewer" || u.screen != "fleet" {
				t.Fatal("verified sign-in did not persist and enter the authorized fleet")
			}
			if c.token != "" {
				t.Fatal("login mutated a client still shared with background requests")
			}
		})
	}
}

func TestTUILoginCancellationAndLateMessages(t *testing.T) {
	c, _ := newClient("https://infra.example.org", "", false)
	u := newTerminalUI(context.Background(), c)
	u.requireLogin("Sign in")
	ctx, cancel := context.WithCancel(context.Background())
	u.login.cancel, u.login.pending = cancel, true
	u.login.uri, u.login.code = "https://id.example.org/verify", "PUBLIC"
	sequence := u.login.sequence
	u.Update(tuiBrowserResult{sequence, errors.New("browser unavailable")})
	if !strings.Contains(u.login.notice, "Open the displayed URL manually") {
		t.Fatal("failed browser launch did not explain manual verification")
	}
	u.Update(tuiBrowserResult{sequence: sequence})
	if u.login.notice != "" {
		t.Fatal("successful browser retry left a failure notice")
	}
	tuiKey(u, "esc")
	if ctx.Err() == nil || u.login.pending || u.login.code != "" || u.login.uri != "" {
		t.Fatal("Esc did not cancel authorization and remove device instructions")
	}
	u.Update(tuiLoginCode{sequence, "https://id.example.org/verify", "STALE", 60})
	u.Update(tuiLoginResult{sequence: sequence, client: c, identity: tuiIdentity{"old-identity", ""}})
	if u.screen != "login" || u.subject != "" || u.login.code != "" {
		t.Fatal("canceled login response restored a previous identity")
	}
	if _, cmd := u.Update(tuiDebounce(u.searchSequence - 1)); cmd != nil {
		t.Fatal("stale fleet search escaped login")
	}
}

func TestTUILoginTokenReplacement(t *testing.T) {
	for _, scenario := range []string{"replace", "changed", "symlink", "unsafe-directory", "canceled"} {
		t.Run(scenario, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "config")
			path := filepath.Join(dir, "token")
			if err := saveToken(path, "old-token"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch scenario {
			case "changed":
				if err := os.WriteFile(path, []byte("another-session\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "unsafe-directory":
				if err := os.Chmod(dir, 0755); err != nil {
					t.Fatal(err)
				}
			case "canceled":
				cancel()
			}
			err := saveTUILoginToken(ctx, path, "new-token", "old-token")
			if scenario == "replace" {
				value, readErr := readToken(path)
				if err != nil || readErr != nil || value != "new-token" {
					t.Fatal("explicit sign-in did not replace the expired token securely")
				}
			} else {
				if err == nil {
					t.Fatal("unsafe or canceled token replacement succeeded")
				}
				raw, readErr := os.ReadFile(path)
				if readErr != nil || strings.Contains(string(raw), "new-token") {
					t.Fatal("failed replacement damaged the existing credential")
				}
			}
			temporary, err := filepath.Glob(filepath.Join(dir, ".token-*"))
			if err != nil || len(temporary) != 0 {
				t.Fatal("temporary credential file was not cleaned up")
			}
		})
	}
}

func TestTUILoginViewResponsiveAndSafe(t *testing.T) {
	c, _ := newClient("https://infra.example.org", "private-token", false)
	for _, size := range [][2]int{{52, 18}, {80, 24}, {100, 30}, {144, 40}, {200, 50}} {
		u := newTerminalUI(context.Background(), c)
		u.width, u.height = size[0], size[1]
		u.requireLogin("Please sign in")
		u.login.issuer = "https://id.example.org"
		u.login.pending = true
		u.login.uri = "https://id.example.org/" + strings.Repeat("long-path/", 15)
		u.login.code = "PUBLIC\x1b[2Jprivate-token"
		for _, key := range []string{"", "pgdown", "pgup", "ctrl+c"} {
			tuiKey(u, key)
			view := ansi.Strip(u.View())
			if strings.Contains(view, "private-token") || strings.Contains(view, "\x1b") {
				t.Fatal("sign-in screen exposed a token or terminal controls")
			}
			footer := ":q Enter quit"
			if key == "ctrl+c" {
				footer = "Press Ctrl-C again to quit."
			}
			if !strings.Contains(view, "SIGN IN TO YOUR WORKSPACE") || !strings.Contains(view, "Esc cancel") || !strings.Contains(view, footer) {
				t.Fatal("scrolling hid the sign-in header or pinned controls")
			}
			lines := strings.Split(view, "\n")
			if len(lines) > size[1] {
				t.Fatal("sign-in view overflowed terminal height")
			}
			for _, line := range lines {
				if lipgloss.Width(line) > size[0] {
					t.Fatal("sign-in view overflowed terminal width")
				}
			}

		}
	}
}

func TestTUILoginCardCenteredAcrossStates(t *testing.T) {
	c, _ := newClient("https://infra.example.org", "private-token", false)
	states := []struct {
		name, expected string
		setup          func(*terminalUI)
	}{
		{"ready", "CREDENTIAL STORAGE", func(u *terminalUI) {}},
		{"starting", "Starting secure device authorization...", func(u *terminalUI) { u.login.pending = true }},
		{"code", "PUBLIC-LOGIN", func(u *terminalUI) {
			u.login.pending = true
			u.login.uri, u.login.code = "https://id.example.org/device", "PUBLIC-LOGIN"
		}},
		{"error", "SIGN-IN NEEDS ATTENTION", func(u *terminalUI) {
			u.login.failure = "Identity provider unavailable. Retry with Enter."
		}},
		{"canceled", "Sign-in canceled.", func(u *terminalUI) {
			u.login.notice = "Sign-in canceled. Press Enter to try again."
		}},
		{"session-only", "INFRAKUBE_TOKEN", func(u *terminalUI) { u.login.sessionOnly = true }},
		{"setup", "Configure this client", func(u *terminalUI) { u.login.issuer = "" }},
	}
	for _, size := range [][2]int{{52, 18}, {80, 24}, {100, 30}, {144, 40}, {200, 50}} {
		heights := make(map[string]int)
		for _, state := range states {
			t.Run(fmt.Sprintf("%dx%d/%s", size[0], size[1], state.name), func(t *testing.T) {
				u := newTerminalUI(context.Background(), c)
				u.width, u.height = size[0], size[1]
				u.requireLogin("")
				u.login.issuer, u.login.clientID = "https://id.example.org/realms/internal-identity", "internal-login-client"
				u.login.options.config = "/tmp/infrakube/example.token"
				state.setup(u)
				view := ansi.Strip(u.View())
				for _, hidden := range []string{"https://id.example.org/realms/internal-identity", "internal-login-client", "Client:"} {
					if strings.Contains(view, hidden) {
						t.Fatalf("sign-in exposed internal identity configuration: %q", hidden)
					}
				}
				for _, expected := range []string{state.expected, "SIGN IN TO YOUR WORKSPACE", "Esc cancel", ":q Enter quit"} {
					if !strings.Contains(view, expected) {
						t.Fatalf("missing sign-in content or pinned controls: %q", expected)
					}
				}
				if size[1] >= 30 && !strings.Contains(view, "I N F R A K U B E") {
					t.Fatal("roomy sign-in card lost its branding")
				}
				border := lipgloss.NormalBorder()
				rows := strings.Split(view, "\n")
				top, bottom, left, cardWidth := -1, -1, -1, 0
				for y, row := range rows {
					if lipgloss.Width(row) > size[0] {
						t.Fatal("sign-in card overflowed terminal width")
					}
					if x := strings.Index(row, border.TopLeft); x >= 0 {
						top, left = y, lipgloss.Width(row[:x])
						cardWidth = lipgloss.Width(strings.TrimSpace(row))
					}
					if strings.Contains(row, border.BottomLeft) {
						bottom = y
					}
				}
				if top < 0 || bottom < top || len(rows) > size[1] {
					t.Fatal("missing or overflowing sign-in card")
				}
				right := size[0] - left - cardWidth
				below := len(rows) - bottom - 1
				if left < 2 || right < 2 || left-right < -1 || left-right > 1 || top-below < -1 || top-below > 1 {
					t.Fatalf("card is not centered: horizontal=%d/%d vertical=%d/%d", left, right, top, below)
				}
				if cardWidth > 86 {
					t.Fatal("sign-in card expanded beyond dialog width")
				}
				heights[state.name] = bottom - top + 1
			})
		}
		if size[1] >= 30 && heights["starting"] >= heights["ready"] {
			t.Fatal("sign-in card height did not adapt to its content")
		}
	}
}

func TestTUILoginPagingPreservesContext(t *testing.T) {
	c, _ := newClient("https://infra.example.org", "", false)
	for _, size := range [][2]int{{52, 18}, {80, 24}, {100, 30}, {144, 40}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			u := newTerminalUI(context.Background(), c)
			u.width, u.height = size[0], size[1]
			var notices []string
			for i := 0; i < 80; i++ {
				notices = append(notices, fmt.Sprintf("notice-%02d", i))
			}
			u.requireLogin(strings.Join(notices, "\n"))
			u.login.issuer = "https://id.example.org"
			initial := ansi.Strip(u.View())
			lastVisible := ""
			for _, field := range strings.Fields(initial) {
				if strings.HasPrefix(field, "notice-") {
					lastVisible = field
				}
			}
			tuiKey(u, "pgdown")
			next := ansi.Strip(u.View())
			if lastVisible == "" || !strings.Contains(next, lastVisible) || strings.Contains(next, "notice-00") {
				t.Fatal("page down skipped content instead of preserving one line of context")
			}
			tuiKey(u, "pgup")
			if !strings.Contains(ansi.Strip(u.View()), "notice-00") {
				t.Fatal("page up did not return to the start of the sign-in content")
			}
		})
	}
}
