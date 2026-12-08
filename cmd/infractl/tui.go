package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/galleybytes/infrakube/pkg/platform"
	"golang.org/x/term"
)

const tuiPageSize = 25
const tuiQuitInterval = 2 * time.Second

var tuiTabs = []struct{ key, name, label string }{
	{"c", "context", "context"},
	{"r", "run", "run"},
	{"C", "changes", "Changes"},
	{"l", "logs", "logs"},
	{"s", "source", "source"},
}

type tuiAction struct {
	name, stackID, runID, digest, reason string
	confirm                              bool
}

type tuiLoaded struct {
	sequence uint64
	data     *terminalUI
	err      error
}

type tuiDebounce uint64
type tuiTick time.Time
type tuiQuitTimeout time.Time
type tuiMutation struct {
	stackID, message string
	err              error
	authSequence     uint64
}

type terminalUI struct {
	c                                     *client
	ctx                                   context.Context
	cancelLoad                            context.CancelFunc
	stacks                                []platform.Stack
	runs                                  []platform.Run
	stack                                 *platform.Stack
	run                                   *platform.Run
	lines                                 []string
	modules                               []platform.Module
	module                                *platform.ModuleDetails
	source                                *platform.StackSource
	text, team, environment               string
	selected, runIndex, resourceIndex     int
	pageOffset, total, runPage, runTotal  int
	hasMore, runsMore                     bool
	latestRun, pinnedRun, kind            string
	tab, message, subject, username       string
	screen, focus, jump                   string
	width, height, navIndex, paletteIndex int
	modalOffset                           int
	busy, mutating, operate, unavailable  bool
	sequence, searchSequence              uint64
	mode, previousQuery, resourceQuery    string
	logQuery                              string
	input                                 textinput.Model
	viewport                              viewport.Model
	action                                *tuiAction
	lastRefresh                           time.Time
	quitPressed                           time.Time
	login                                 tuiLoginState
}

func newTerminalUI(ctx context.Context, c *client) *terminalUI {
	input := textinput.New()
	input.Prompt, input.CharLimit = "> ", 1024
	return &terminalUI{
		c: c, ctx: ctx, screen: "fleet", focus: "list", tab: "context", kind: "plan",
		width: 100, height: 30, input: input, viewport: viewport.New(60, 16),
	}
}

func runTUI(ctx context.Context, c *client, o options, in, out *os.File) error {
	if in == nil || out == nil || !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		return errors.New("tui requires a terminal on stdin and stdout")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTSTP)
	defer stop()
	model := newTerminalUI(ctx, c)
	model.login.options = o
	model.login.issuer, model.login.clientID = loginDefaults(o)
	model.login.sessionOnly = os.Getenv("INFRAKUBE_TOKEN") != ""
	program := tea.NewProgram(model, tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out),
		tea.WithAltScreen(), tea.WithMouseCellMotion())
	_, err := program.Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func (u *terminalUI) Init() tea.Cmd {
	if u.c.token == "" {
		u.requireLogin("Sign in to load your authorized workspace.")
		return tuiClock()
	}
	return tea.Batch(u.reload(), tuiClock())
}

func tuiClock() tea.Cmd {
	return tea.Tick(15*time.Second, func(t time.Time) tea.Msg { return tuiTick(t) })
}

func (u *terminalUI) reload() tea.Cmd {
	if u.cancelLoad != nil {
		u.cancelLoad()
	}
	ctx := u.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, u.cancelLoad = context.WithCancel(ctx)
	u.sequence++
	sequence := u.sequence
	snapshot := *u
	u.busy = true
	return func() tea.Msg {
		err := snapshot.refresh(ctx)
		return tuiLoaded{sequence, &snapshot, err}
	}
}

func (u *terminalUI) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case tea.WindowSizeMsg:
		u.width, u.height = max(1, msg.Width), max(1, msg.Height)
		if navWidth, _, _, _ := u.sizes(); navWidth == 0 && u.focus == "nav" {
			u.focus = "list"
		}
		u.rebuildContent()
	case tuiTick:
		if u.screen != "login" && !u.busy && !u.mutating && u.mode == "" {
			return u, tea.Batch(u.reload(), tuiClock())
		}
		return u, tuiClock()
	case tuiQuitTimeout:
		if u.quitPressed.Equal(time.Time(msg)) {
			u.quitPressed = time.Time{}
		}
	case tuiDebounce:
		if u.screen != "login" && uint64(msg) == u.searchSequence {
			u.pageOffset, u.selected = 0, 0
			return u, u.reload()
		}
	case tuiLoaded:
		if msg.sequence != u.sequence {
			return u, nil
		}
		u.busy = false
		if msg.err != nil {
			if isUnauthorized(msg.err) {
				u.requireLogin("Your sign-in expired or was rejected. Sign in again to continue.")
				return u, nil
			}
			u.unavailable = true
			u.message = u.safe(msg.err.Error()) + " | R retries; displayed data may be stale."
			return u, nil
		}
		detailAddress, detailRun := "", ""
		if u.focus == "detail" && u.run != nil {
			detailRun = u.run.ID
			changes := u.resources()
			if u.resourceIndex >= 0 && u.resourceIndex < len(changes) {
				detailAddress = changes[u.resourceIndex].Address
			}
		}
		data := msg.data
		if u.unavailable {
			u.message = ""
		}
		u.unavailable = false
		u.stacks, u.runs, u.stack, u.run, u.lines = data.stacks, data.runs, data.stack, data.run, data.lines
		u.modules, u.module = data.modules, data.module
		u.source = data.source
		u.subject, u.username, u.operate = data.subject, data.username, data.operate
		u.total, u.hasMore, u.runTotal, u.runsMore = data.total, data.hasMore, data.runTotal, data.runsMore
		u.latestRun, u.runIndex = data.latestRun, data.runIndex
		if u.focus == "detail" {
			u.focus = "list"
			if u.run != nil && u.run.ID == detailRun {
				for i, change := range u.resources() {
					if change.Address == detailAddress {
						u.resourceIndex, u.focus = i, "detail"
						break
					}
				}
			}
			if u.focus != "detail" {
				u.viewport.GotoTop()
			}
		}
		if u.run != nil && !u.isLatest() {
			u.pinnedRun = u.run.ID
		}
		u.selected = min(u.selected, max(0, u.listLength()-1))
		u.lastRefresh = time.Now()
		u.rebuildContent()
	case tuiMutation:
		if msg.authSequence != u.login.sequence {
			return u, nil
		}
		u.mutating = false
		if msg.err != nil {
			if isUnauthorized(msg.err) {
				u.requireLogin("Authentication is required. The action was not retried; verify its outcome after signing in.")
				return u, nil
			}
			u.unavailable = true
			u.message = u.safe(msg.err.Error()) + " | Outcome not confirmed. Refresh before retrying."
			return u, nil
		}
		u.message = msg.message
		if u.stack != nil && u.stack.ID == msg.stackID {
			u.pinnedRun, u.runPage, u.runIndex = "", 0, 0
			return u, u.reload()
		}
	case tuiLoginCode:
		if msg.sequence == u.login.sequence && u.login.pending {
			u.login.uri, u.login.code = msg.uri, msg.code
			u.login.expires = time.Now().Add(time.Duration(msg.expires) * time.Second)
			u.login.scroll = 0
		}
	case tuiLoginResult:
		return u, u.finishLogin(msg)
	case tuiBrowserResult:
		if msg.sequence == u.login.sequence && u.screen == "login" && u.login.pending {
			u.login.notice = ""
			if msg.err != nil {
				u.login.notice = "Browser could not be opened. Open the displayed URL manually."
			}
		}
	case tea.MouseMsg:
		u.quitPressed = time.Time{}
		if u.mode != "" {
			return u, nil
		}
		if msg.Button == tea.MouseButtonWheelDown || msg.Button == tea.MouseButtonWheelUp {
			delta := 3
			if msg.Button == tea.MouseButtonWheelUp {
				delta = -3
			}
			if u.screen == "login" {
				u.login.scroll = max(0, u.login.scroll+delta)
			} else {
				u.moveSelection(delta)
			}
		}
	case tea.KeyMsg:
		if msg.Type == tea.KeyRunes && len(msg.Runes) > 1 && !msg.Paste && !msg.Alt && u.mode == "" {
			var commands []tea.Cmd
			for _, char := range msg.Runes {
				_, cmd := u.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{char}})
				if cmd != nil {
					commands = append(commands, cmd)
				}
			}
			return u, tea.Batch(commands...)
		}
		key := msg.String()
		if key == "ctrl+c" && !msg.Paste {
			if u.quitArmed() {
				return u, tea.Quit
			}
			u.quitPressed = time.Now()
			pressed := u.quitPressed
			return u, tea.Tick(tuiQuitInterval, func(time.Time) tea.Msg { return tuiQuitTimeout(pressed) })
		}
		u.quitPressed = time.Time{}
		if u.mode != "" {
			return u, u.modalKey(msg)
		}
		if msg.Paste {
			return u, nil
		}
		if u.screen == "login" {
			return u, u.loginKey(key)
		}
		if u.jump != "" {
			u.jump = ""
			switch key {
			case "s":
				return u, u.navigate("fleet")
			case "m":
				return u, u.navigate("modules")
			case "g":
				if u.focus != "detail" {
					u.selected, u.resourceIndex = 0, 0
					u.rebuildContent()
				}
				u.viewport.GotoTop()
			}
			return u, nil
		}
		if u.screen == "stack" {
			for _, tab := range tuiTabs {
				if key == tab.key {
					return u, u.selectTab(tab.name)
				}
			}
		}
		switch key {
		case "?", "f1":
			u.modalOffset = 0
			u.mode = "help"
		case "ctrl+k", ":":
			u.beginInput("palette", "")
		case "/":
			if u.screen == "stack" && u.tab == "changes" {
				u.beginInput("resources", u.resourceQuery)
			} else if u.screen == "stack" && u.tab == "logs" {
				u.beginInput("logs", u.logQuery)
			} else {
				u.beginInput("search", u.query())
			}
		case "t", "e":
			u.beginInput(map[string]string{"t": "team", "e": "environment"}[key],
				map[string]string{"t": u.team, "e": u.environment}[key])
		case "g":
			u.jump = "g"
		case "tab", "shift+tab":
			panes := []string{"list"}
			if navWidth, _, _, _ := u.sizes(); navWidth > 0 {
				panes = append([]string{"nav"}, panes...)
			}
			if u.screen == "stack" && u.tab == "changes" && len(u.resources()) > 0 {
				panes = append(panes, "detail")
			}
			for i, pane := range panes {
				if u.focus == pane {
					delta := 1
					if key == "shift+tab" {
						delta = len(panes) - 1
					}
					u.focus = panes[(i+delta)%len(panes)]
					break
				}
			}
		case "left":
			if navWidth, _, _, _ := u.sizes(); navWidth > 0 {
				u.focus = "nav"
			}
		case "right":
			if u.focus != "detail" {
				u.focus = "list"
			}
		case "j", "down":
			u.moveSelection(1)
		case "k", "up":
			u.moveSelection(-1)
		case "pgdown", "ctrl+d":
			if u.screen == "fleet" || u.screen == "modules" {
				u.moveSelection(max(1, u.height-14))
			} else {
				u.viewport.HalfPageDown()
			}
		case "pgup", "ctrl+u":
			if u.screen == "fleet" || u.screen == "modules" {
				u.moveSelection(-max(1, u.height-14))
			} else {
				u.viewport.HalfPageUp()
			}
		case "G", "end":
			if u.focus == "detail" {
				u.viewport.GotoBottom()
				break
			}
			u.selected = max(0, u.listLength()-1)
			u.resourceIndex = max(0, len(u.resources())-1)
			u.rebuildContent()
			u.viewport.GotoBottom()
		case "home":
			if u.focus == "detail" {
				u.viewport.GotoTop()
				break
			}
			u.selected, u.resourceIndex = 0, 0
			u.rebuildContent()
			u.viewport.GotoTop()
		case "enter":
			if u.focus == "nav" {
				if u.navIndex == 2 {
					u.mode = "help"
				} else {
					return u, u.navigate([]string{"fleet", "modules"}[u.navIndex])
				}
			} else {
				return u, u.openSelected()
			}
		case "esc", "b", "alt+left", "backspace":
			if u.focus == "detail" {
				u.focus = "list"
				return u, nil
			}
			if u.screen == "stack" {
				return u, u.navigate("fleet")
			} else if u.screen == "module" {
				return u, u.navigate("modules")
			}
			u.focus = "list"
		case "R", "ctrl+r":
			u.message = ""
			return u, u.reload()
		case "f":
			if u.focus == "detail" {
				u.focus = "list"
			}
			u.text, u.team, u.environment, u.resourceQuery, u.logQuery = "", "", "", "", ""
			u.pageOffset, u.selected, u.resourceIndex = 0, 0, 0
			u.rebuildContent()
			return u, u.reload()
		case "n", "N":
			if u.screen == "fleet" {
				if key == "n" && u.hasMore {
					u.pageOffset += tuiPageSize
				} else if key == "N" && u.pageOffset > 0 {
					u.pageOffset = max(0, u.pageOffset-tuiPageSize)
				} else {
					return u, nil
				}
				u.selected = 0
				return u, u.reload()
			}
		case "[", "]":
			return u, u.stepRun(key == "]")
		case "L":
			if u.focus == "detail" {
				u.focus = "list"
			}
			u.message = ""
			u.pinnedRun, u.runPage, u.runIndex = "", 0, 0
			return u, u.reload()
		case "D":
			if u.screen == "stack" && u.isLatest() {
				if u.kind == "drift" {
					u.kind = "plan"
				} else {
					u.kind = "drift"
				}
				u.run, u.runs, u.lines = nil, nil, nil
				u.pinnedRun, u.runPage, u.runIndex = "", 0, 0
				return u, u.reload()
			}
		case "p", "d", "h", "a", "x":
			u.beginAction(map[string]string{"p": "plan", "d": "drift", "h": "request-review", "a": "approve", "x": "deny"}[key])
		}
	default:
		if u.mode != "" && u.mode != "help" && (u.action == nil || !u.action.confirm) {
			return u, u.updateInput(message)
		}
	}
	return u, nil
}

func (u *terminalUI) quitArmed() bool {
	return !u.quitPressed.IsZero() && time.Since(u.quitPressed) < tuiQuitInterval
}

func (u *terminalUI) selectTab(name string) tea.Cmd {
	if !u.tabAvailable(name) {
		return nil
	}
	u.tab, u.focus = name, "list"
	u.viewport.GotoTop()
	u.rebuildContent()
	if name == "source" || name == "logs" {
		return u.reload()
	}
	return nil
}

func (u *terminalUI) tabAvailable(name string) bool {
	return u.isLatest() || (name != "context" && name != "source")
}

func (u *terminalUI) navigate(screen string) tea.Cmd {
	u.screen, u.focus, u.mode = screen, "list", ""
	u.message = ""
	u.stack, u.run, u.module = nil, nil, nil
	u.source = nil
	u.selected = 0
	u.viewport.GotoTop()
	return u.reload()
}

func (u *terminalUI) openSelected() tea.Cmd {
	if u.screen == "stack" && u.tab == "changes" && len(u.resources()) > 0 {
		u.focus = "detail"
		return nil
	}
	if u.screen == "fleet" && u.selected < len(u.stacks) {
		u.focus, u.message = "list", ""
		stack := u.stacks[u.selected]
		u.stack, u.screen, u.tab, u.kind = &stack, "stack", "context", "plan"
		u.source = nil
		u.run, u.runs, u.lines = nil, nil, nil
		u.pinnedRun, u.runIndex, u.runPage, u.latestRun = "", 0, 0, ""
		u.resourceIndex, u.resourceQuery, u.logQuery = 0, "", ""
		return u.reload()
	}
	if u.screen == "modules" && u.selected < len(u.modules) {
		u.focus, u.message = "list", ""
		u.module = &platform.ModuleDetails{Module: u.modules[u.selected]}
		u.screen = "module"
		return u.reload()
	}
	return nil
}

func (u *terminalUI) listLength() int {
	if u.screen == "modules" {
		return len(u.modules)
	}
	return len(u.stacks)
}

func (u *terminalUI) moveSelection(delta int) {
	if u.focus == "nav" {
		u.navIndex = max(0, min(2, u.navIndex+delta))
	} else if u.screen == "fleet" || u.screen == "modules" {
		u.selected = max(0, min(max(0, u.listLength()-1), u.selected+delta))
	} else if u.screen == "stack" && u.tab == "changes" && u.focus != "detail" {
		u.resourceIndex = max(0, min(max(0, len(u.resources())-1), u.resourceIndex+delta))
		u.viewport.GotoTop()
		u.rebuildContent()
	} else {
		u.viewport.SetYOffset(max(0, u.viewport.YOffset+delta))
	}
}

func (u *terminalUI) stepRun(older bool) tea.Cmd {
	if u.screen != "stack" || u.busy || len(u.runs) == 0 {
		return nil
	}
	index := u.runIndex - 1
	if older {
		index = u.runIndex + 1
	}
	if index >= 0 && index < len(u.runs) {
		u.runIndex, u.pinnedRun = index, u.runs[index].ID
	} else if older && u.runsMore {
		u.runPage += tuiPageSize
		u.runIndex, u.pinnedRun = 0, ""
	} else if !older && u.runPage > 0 {
		u.runPage = max(0, u.runPage-tuiPageSize)
		u.runIndex, u.pinnedRun = tuiPageSize-1, ""
	} else {
		return nil
	}
	if u.focus == "detail" {
		u.focus = "list"
	}
	u.run, u.lines, u.source = nil, nil, nil
	u.message = ""
	u.viewport.GotoTop()
	cmd := u.reload()
	u.rebuildContent()
	return cmd
}

func (u *terminalUI) isLatest() bool {
	if u.run != nil && u.latestRun != "" {
		return u.run.ID == u.latestRun
	}
	return u.pinnedRun == "" && u.runPage == 0 && u.runIndex == 0
}

func (u *terminalUI) beginInput(mode, value string) {
	if mode == "resources" {
		u.focus = "list"
	}
	u.mode, u.previousQuery = mode, value
	u.input.SetValue(value)
	u.input.CursorEnd()
	u.input.Focus()
	u.paletteIndex = 0
	u.modalOffset = 0
}

func (u *terminalUI) modalKey(msg tea.KeyMsg) tea.Cmd {
	key := msg.String()
	if !msg.Paste && (u.mode == "help" || u.mode == "action") {
		switch key {
		case "pgdown", "ctrl+d":
			u.modalOffset += max(1, u.height-8)
			return nil
		case "pgup", "ctrl+u":
			u.modalOffset = max(0, u.modalOffset-max(1, u.height-8))
			return nil
		}
	}
	if key == "esc" || u.mode == "help" && (key == "?" || key == "q" || key == "enter") {
		mode := u.mode
		u.searchSequence++
		if mode == "search" {
			u.setQuery(u.previousQuery)
		} else if mode == "resources" {
			u.resourceQuery = u.previousQuery
		} else if mode == "logs" {
			u.logQuery = u.previousQuery
		}
		u.mode, u.action = "", nil
		u.rebuildContent()
		if mode == "search" && u.screen == "fleet" {
			u.pageOffset, u.selected = 0, 0
			return u.reload()
		}
		return nil
	}
	if u.mode == "help" {
		return nil
	}
	if u.mode == "action" {
		if u.action.confirm {
			if key == "enter" && !msg.Paste {
				return u.submitAction()
			}
			return nil
		}
		if key == "enter" && !msg.Paste {
			value := strings.TrimSpace(u.input.Value())
			if len(value) > 1024 {
				u.message = "Comment must not exceed 1024 bytes."
				return nil
			}
			u.action.reason, u.action.confirm = value, true
			return nil
		}
	}
	if u.mode == "palette" {
		if key == "down" || key == "ctrl+n" {
			u.paletteIndex = min(max(0, len(u.palette())-1), u.paletteIndex+1)
			return nil
		}
		if key == "up" || key == "ctrl+p" {
			u.paletteIndex = max(0, u.paletteIndex-1)
			return nil
		}
		if key == "enter" && !msg.Paste {
			return u.executePalette()
		}
	}
	if key == "enter" && !msg.Paste && u.mode != "action" && u.mode != "palette" {
		mode, value := u.mode, strings.TrimSpace(u.input.Value())
		u.mode = ""
		u.searchSequence++
		switch mode {
		case "search":
			u.setQuery(value)
			u.screen, u.stack, u.run = "fleet", nil, nil
			u.pageOffset, u.selected = 0, 0
			return u.reload()
		case "team", "environment":
			if mode == "team" {
				u.team = value
			} else {
				u.environment = value
			}
			u.screen, u.stack, u.run = "fleet", nil, nil
			u.pageOffset, u.selected = 0, 0
			return u.reload()
		}
		u.rebuildContent()
		return nil
	}
	return u.updateInput(msg)
}

func (u *terminalUI) updateInput(msg tea.Msg) tea.Cmd {
	previous := u.input.Value()
	var cmd tea.Cmd
	u.input, cmd = u.input.Update(msg)
	u.input.SetValue(u.safe(u.input.Value()))
	if previous == u.input.Value() {
		return cmd
	}
	switch u.mode {
	case "search":
		u.setQuery(u.input.Value())
		if u.screen == "fleet" {
			u.searchSequence++
			sequence := u.searchSequence
			u.sequence++
			if u.cancelLoad != nil {
				u.cancelLoad()
			}
			return tea.Tick(300*time.Millisecond, func(time.Time) tea.Msg { return tuiDebounce(sequence) })
		}
	case "resources":
		u.resourceQuery, u.resourceIndex = u.input.Value(), 0
		u.rebuildContent()
	case "logs":
		u.logQuery = u.input.Value()
		u.rebuildContent()
	case "palette":
		u.paletteIndex = 0
	}
	return cmd
}

func (u *terminalUI) query() string {
	var parts []string
	if u.team != "" {
		parts = append(parts, "team:"+u.team)
	}
	if u.environment != "" {
		parts = append(parts, "env:"+u.environment)
	}
	return strings.TrimSpace(strings.Join(append(parts, u.text), " "))
}

func (u *terminalUI) setQuery(value string) {
	u.text, u.team, u.environment = "", "", ""
	var words []string
	for _, word := range strings.Fields(value) {
		if strings.HasPrefix(word, "team:") {
			u.team = strings.TrimPrefix(word, "team:")
		} else if strings.HasPrefix(word, "env:") {
			u.environment = strings.TrimPrefix(word, "env:")
		} else {
			words = append(words, word)
		}
	}
	u.text = strings.Join(words, " ")
}

func (u *terminalUI) filtered() []platform.Stack {
	var out []platform.Stack
	for _, stack := range u.stacks {
		haystack := strings.ToLower(strings.Join([]string{stack.ID, stack.Name, stack.Namespace, stack.Team,
			stack.Environment, stack.Account, stack.Region, stack.Module, stack.Status}, " "))
		if strings.Contains(haystack, strings.ToLower(u.text)) &&
			strings.Contains(strings.ToLower(stack.Team), strings.ToLower(u.team)) &&
			strings.Contains(strings.ToLower(stack.Environment), strings.ToLower(u.environment)) {
			out = append(out, stack)
		}
	}
	return out
}

func tuiGet[T any](ctx context.Context, c *client, path string, target *T) error {
	data, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return errors.New("API returned an unexpected response; refresh before taking action")
	}
	return nil
}

func tuiCollection[T any](ctx context.Context, c *client, path string) (platform.Page[T], error) {
	var page platform.Page[T]
	raw, err := c.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return page, err
	}
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		err = json.Unmarshal(raw, &page.Items)
		page.Total = len(page.Items)
	} else {
		err = json.Unmarshal(raw, &page)
	}
	if err != nil {
		return page, errors.New("API returned an invalid collection")
	}
	return page, nil
}

func (u *terminalUI) refresh(ctx context.Context) error {
	if u.subject == "" {
		var identity struct {
			Subject, Username string
		}
		if err := tuiGet(ctx, u.c, "/api/v1/me", &identity); err != nil {
			return err
		}
		if identity.Subject == "" {
			return errors.New("identity response did not contain a subject")
		}
		u.subject, u.username = identity.Subject, identity.Username
	}
	if u.screen == "modules" {
		var modules []platform.Module
		if err := tuiGet(ctx, u.c, "/api/v1/modules", &modules); err != nil {
			return err
		}
		u.modules = modules
		return nil
	}
	if u.screen == "module" && u.module != nil {
		id, err := identifier(u.module.Name)
		if err != nil {
			return err
		}
		var details platform.ModuleDetails
		if err := tuiGet(ctx, u.c, "/api/v1/modules/"+id, &details); err != nil {
			return err
		}
		u.module = &details
		return nil
	}
	if u.stack == nil {
		query := url.Values{"limit": {fmt.Sprint(tuiPageSize)}, "offset": {fmt.Sprint(u.pageOffset)}}
		for key, value := range map[string]string{"search": u.text, "team": u.team, "environment": u.environment} {
			if value != "" {
				query.Set(key, value)
			}
		}
		page, err := tuiCollection[platform.Stack](ctx, u.c, "/api/v1/stacks?"+query.Encode())
		u.stacks, u.total, u.hasMore = page.Items, page.Total, page.HasMore
		return err
	}
	id, err := identifier(u.stack.ID)
	if err != nil {
		return err
	}
	var stack struct {
		platform.Stack
		Capabilities *platform.StackCapabilities `json:"capabilities"`
	}
	if err := tuiGet(ctx, u.c, "/api/v1/stacks/"+id, &stack); err != nil {
		return err
	}
	u.stack, u.operate = &stack.Stack, stack.Capabilities != nil && stack.Capabilities.Operate
	kind := u.kind
	if kind == "" {
		kind = "plan"
	}
	query := url.Values{"limit": {fmt.Sprint(tuiPageSize)}, "offset": {fmt.Sprint(u.runPage)}, "kind": {kind}}
	page, err := tuiCollection[platform.Run](ctx, u.c, "/api/v1/stacks/"+id+"/runs?"+query.Encode())
	if err != nil {
		return err
	}
	u.runs, u.runTotal, u.runsMore, u.latestRun = page.Items, page.Total, page.HasMore, page.LatestRun
	sort.SliceStable(u.runs, func(i, j int) bool { return u.runs[i].CreatedAt.After(u.runs[j].CreatedAt) })
	u.run, u.lines, u.source = nil, nil, nil
	if len(u.runs) > 0 {
		u.runIndex = min(u.runIndex, len(u.runs)-1)
		if u.pinnedRun != "" {
			found := false
			for i, run := range u.runs {
				if run.ID == u.pinnedRun {
					u.runIndex, found = i, true
				}
			}
			if !found {
				return errors.New("selected historical run moved outside this page; use L for latest")
			}
		}
		runID, err := identifier(u.runs[u.runIndex].ID)
		if err != nil {
			return err
		}
		if err := tuiGet(ctx, u.c, "/api/v1/runs/"+runID, &u.run); err != nil {
			return err
		}
	}
	if !u.tabAvailable(u.tab) {
		u.tab = "run"
	}
	if u.tab == "source" {
		var source platform.StackSource
		if err := tuiGet(ctx, u.c, "/api/v1/stacks/"+id+"/source", &source); err != nil {
			return err
		}
		u.source = &source
	}
	if u.tab != "logs" || u.run == nil {
		return nil
	}
	runID, err := identifier(u.run.ID)
	if err != nil {
		return err
	}
	var logs struct {
		Lines []string `json:"lines"`
	}
	if err := tuiGet(ctx, u.c, "/api/v1/runs/"+runID+"/logs", &logs); err != nil {
		if isUnauthorized(err) {
			return err
		}
		u.lines = []string{"Logs unavailable: " + u.safe(err.Error())}
		return nil
	}
	u.lines = logs.Lines
	return nil
}

func (u *terminalUI) beginAction(name string) {
	if problem := u.actionProblem(name); problem != "" {
		u.message = problem
		return
	}
	u.message = ""
	action := &tuiAction{name: name, stackID: u.stack.ID}
	if u.run != nil {
		action.runID, action.digest = u.run.ID, u.run.PlanDigest
	}
	u.beginInput("action", "")
	u.action = action
}

func (u *terminalUI) actionProblem(name string) string {
	if u.screen != "stack" || u.stack == nil || u.busy || u.mutating || u.unavailable || !u.isLatest() {
		return "Actions require a loaded latest stack view. Historical runs and stale data are read-only."
	}
	if name == "plan" || name == "drift" {
		if !u.operate {
			return "Your current stack permissions do not allow requesting runs."
		}
	} else {
		if u.run == nil || u.run.PlanDigest == "" || u.run.Kind == "drift" ||
			u.run.Status != "AwaitingApproval" || !validPlanDigest(u.run.PlanDigest) {
			return "Select an eligible saved infrastructure plan before recording a decision."
		}
		allowed := name == "request-review" && reviewRequestEligible(u.run) ||
			name == "approve" && approvalEligible(u.run, u.subject) ||
			name == "deny" && u.run.Capabilities != nil && u.run.Capabilities.Deny
		if !allowed {
			return "The selected plan does not grant this action to your identity."
		}
	}
	return ""
}

func (u *terminalUI) submitAction() tea.Cmd {
	if u.action == nil || !u.action.confirm || u.mutating {
		return nil
	}
	action := *u.action
	if problem := u.actionProblem(action.name); problem != "" {
		u.mode, u.action = "", nil
		u.message = problem
		return nil
	}
	if u.stack == nil || u.stack.ID != action.stackID || !u.isLatest() ||
		(action.name != "plan" && action.name != "drift" &&
			(u.run == nil || u.run.ID != action.runID || u.run.PlanDigest != action.digest)) {
		u.mode, u.action = "", nil
		u.message = "Selection changed. Reopen confirmation for the current plan."
		return nil
	}
	u.mode, u.action, u.mutating = "", nil, true
	ctx, c, sequence := u.ctx, u.c, u.login.sequence
	return func() tea.Msg {
		id, err := identifier(action.stackID)
		if err != nil {
			return tuiMutation{err: err, authSequence: sequence}
		}
		path := "/api/v1/stacks/" + id + "/runs"
		var body any = platform.CreateRunRequest{Kind: action.name}
		if action.name != "plan" && action.name != "drift" {
			id, err = identifier(action.runID)
			if err != nil {
				return tuiMutation{err: err, authSequence: sequence}
			}
			path = "/api/v1/runs/" + id + "/" + action.name
			body = platform.DecisionRequest{PlanDigest: action.digest, Reason: action.reason}
		}
		_, err = c.request(ctx, http.MethodPost, path, body)
		return tuiMutation{action.stackID, "Recorded " + action.name + " for " + action.stackID + ". Refreshing evidence.", err, sequence}
	}
}
