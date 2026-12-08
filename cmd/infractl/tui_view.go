package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/galleybytes/infrakube/pkg/platform"
)

var (
	tuiInk    = lipgloss.NewStyle().Foreground(lipgloss.Color("#D5E4ED"))
	tuiMuted  = lipgloss.NewStyle().Foreground(lipgloss.Color("#8096A7"))
	tuiAccent = lipgloss.NewStyle().Foreground(lipgloss.Color("#65DCCE")).Bold(true)
	tuiBlue   = lipgloss.NewStyle().Foreground(lipgloss.Color("#83BCFA"))
	tuiGood   = lipgloss.NewStyle().Foreground(lipgloss.Color("#98D99A"))
	tuiWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("#F2C779"))
	tuiBad    = lipgloss.NewStyle().Foreground(lipgloss.Color("#FF929C"))
	tuiSelect = lipgloss.NewStyle().Foreground(lipgloss.Color("#E4FFF8")).Background(lipgloss.Color("#20443F")).Bold(true)
)

func (u *terminalUI) safe(value string) string {
	if u.c != nil {
		return u.c.safe(value)
	}
	return terminalText(value)
}

func (u *terminalUI) line(value string) string {
	return strings.Join(strings.Fields(u.safe(value)), " ")
}

func tuiFit(value string, width int) string {
	width = max(0, width)
	value = ansi.Truncate(value, width, "")
	return value + strings.Repeat(" ", max(0, width-lipgloss.Width(value)))
}

func tuiWrap(value string, width int) string {
	width = max(1, width)
	var lines []string
	for _, line := range strings.Split(value, "\n") {
		line = strings.ReplaceAll(line, "\t", "    ")
		for len(line) > width {
			lines = append(lines, line[:width])
			line = line[width:]
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func tuiPanel(title, content string, width, height int, active bool) string {
	if width < 4 || height < 3 {
		return ""
	}
	style := tuiMuted
	if active {
		style = tuiAccent
	}
	border := lipgloss.NormalBorder()
	title = ansi.Truncate(" "+title+" ", width-4, "")
	top := style.Render(border.TopLeft + border.Top + title + strings.Repeat(border.Top, max(0, width-3-lipgloss.Width(title))) + border.TopRight)
	lines := strings.Split(content, "\n")
	result := []string{top}
	for row := 0; row < height-2; row++ {
		line := ""
		if row < len(lines) {
			line = lines[row]
		}
		result = append(result, style.Render(border.Left)+" "+tuiFit(line, width-4)+" "+style.Render(border.Right))
	}
	result = append(result, style.Render(border.BottomLeft+strings.Repeat(border.Bottom, width-2)+border.BottomRight))
	return strings.Join(result, "\n")
}

func tuiStatus(status string) string {
	style := tuiBlue
	switch strings.ToLower(status) {
	case "succeeded", "ready", "healthy":
		style = tuiGood
	case "failed", "error", "denied", "blocked":
		style = tuiBad
	case "stale", "drifted", "awaitingapproval":
		style = tuiWarn
	}
	if status == "" {
		status = "Unknown"
	}
	return style.Render(status)
}

func (u *terminalUI) sizes() (nav, main, inspector, height int) {
	width := max(1, u.width)
	height = max(3, u.height-7)
	if width >= 90 {
		nav = 22
		width--
	}
	if u.width >= 132 {
		inspector = 32
		width--
	}
	main = width - nav - inspector
	return
}

func (u *terminalUI) View() string {
	if u.width < 52 || u.height < 18 {
		lines := []string{"INFRAKUBE / terminal workspace", "Resize to at least 52 columns x 18 rows.", ":q Enter or Ctrl-C twice to quit."}
		if u.quitArmed() {
			lines[2] = "Press Ctrl-C again to quit."
		}
		for i := range lines {
			lines[i] = tuiFit(lines[i], u.width)
		}
		return strings.Join(lines[:min(len(lines), u.height)], "\n")
	}
	if u.mode == "palette" || u.mode == "help" || u.mode == "action" {
		view := u.overlay()
		if u.quitArmed() {
			view += "\n" + tuiFit(tuiWarn.Render("Press Ctrl-C again to quit."), u.width)
		}
		return view
	}
	if u.screen == "login" {
		return u.loginView()
	}
	navWidth, mainWidth, inspectorWidth, bodyHeight := u.sizes()
	var panes []string
	if navWidth > 0 {
		panes = append(panes, tuiPanel("WORKSPACE", u.navigation(navWidth-4), navWidth, bodyHeight, u.focus == "nav"), " ")
	}
	title, content := u.mainContent(mainWidth-4, bodyHeight-2)
	panes = append(panes, tuiPanel(title, content, mainWidth, bodyHeight, u.focus == "list"))
	if inspectorWidth > 0 {
		panes = append(panes, " ", tuiPanel("INSPECTOR", u.inspector(inspectorWidth-4), inspectorWidth, bodyHeight, false))
	}
	body := lipgloss.JoinHorizontal(lipgloss.Top, panes...)
	status := u.message
	if u.mutating {
		status = "SUBMITTING | No automatic retry. Keep this identity and verify the outcome."
	} else if u.busy {
		status = "SYNC | Fetching current scoped API evidence. Navigation and exit remain responsive."
	} else if status == "" {
		status = "LIVE | " + u.line(u.screen)
	}
	if u.jump != "" {
		status = "GO TO | s stacks   m modules   g first row   Esc cancel"
	}
	var footer string
	if u.screen == "fleet" {
		footer = "/ search  Enter open  j/k move  n/N pages  g m modules  : commands  ? help  :q Enter quit"
	} else if u.screen == "modules" {
		footer = "Enter source/docs  j/k select  g s stacks  : commands  ? help  :q Enter quit"
	} else {
		footer = "c context  r run  C Changes  l logs  s source | [ ] history | b back | : commands | ? help | :q Enter quit"
		if u.screen == "stack" && !u.isLatest() {
			footer = "r run  C Changes  l logs | [ ] history | L latest | b back | : commands | ? help | :q Enter quit"
		}
	}
	if u.screen == "stack" && u.tab == "changes" {
		footer = "Up/Down select  Enter detail  / filter  ? help  :q Enter quit"
		if u.focus == "detail" {
			footer = "Up/Down scroll  Esc/b resources  ? help  :q Enter quit"
		}
	}
	footerWidth, refreshed := u.width, ""
	if !u.lastRefresh.IsZero() {
		refreshed = "refreshed " + u.lastRefresh.Format("15:04:05")
		footerWidth -= lipgloss.Width(refreshed) + 2
	}
	if lipgloss.Width(footer) > footerWidth {
		footer = "/ find  Enter open  ? help  :q Enter quit"
		if u.screen == "stack" || u.screen == "module" {
			footer = "c/r/C/l/s tabs  b back  ? help  :q Enter quit"
			if u.screen == "stack" && !u.isLatest() {
				footer = "r/C/l tabs  L latest  b back  ? help  :q Enter quit"
			}
		}
	}
	if lipgloss.Width(footer) > footerWidth {
		footer = "Enter open ? help :q Enter quit"
		if u.screen == "stack" || u.screen == "module" {
			footer = "b back ? help :q Enter quit"
		}
	}
	footerLine := tuiFit(tuiMuted.Render(footer), footerWidth)
	if refreshed != "" {
		footerLine += "  " + tuiMuted.Render(refreshed)
	}
	if u.mode != "" {
		status = strings.ToUpper(u.mode) + " | Enter apply / Esc cancel"
	}
	statusLine := tuiBlue.Render(u.line(status))
	if u.mode != "" {
		u.input.Width = max(8, u.width-26)
		statusLine = tuiAccent.Render(strings.ToUpper(u.mode)+" > ") + u.input.View()
	}
	if u.quitArmed() {
		statusLine = tuiWarn.Render("Press Ctrl-C again to quit, or :q Enter.")
	}
	return u.banner() + "\n\n" + body + "\n" +
		tuiFit(statusLine, u.width) + "\n" +
		footerLine
}

func (u *terminalUI) banner() string {
	origin, identity := "API", u.username
	if u.c != nil {
		origin = u.c.base.Host
	}
	if identity == "" {
		identity = u.subject
	}
	if identity == "" {
		identity = "authenticating..."
	}
	brand := []string{
		"     _____     I N F R A K U B E",
		"    /____/|    INFRASTRUCTURE CONTROL",
		"   |    | /    " + u.line(origin),
		"   |____|/     " + u.line(identity),
	}
	trail := []string{
		strings.ToUpper(u.screen) + " / YOUR AUTHORIZED WORKSPACE",
		"Saved plans. Explicit review. Verified changes.",
		"/ search   : command palette   ? keyboard atlas",
		"15s live refresh / no automatic approvals",
	}
	for i := range brand {
		if u.width >= 100 {
			brand[i] = tuiFit(tuiAccent.Render(brand[i]), 48) + tuiMuted.Render(u.line(trail[i]))
		} else {
			brand[i] = tuiAccent.Render(brand[i])
		}
		brand[i] = tuiFit(brand[i], u.width)
	}
	return strings.Join(brand, "\n")
}

func (u *terminalUI) navigation(width int) string {
	var lines []string
	for i, item := range []string{"Stacks       g s", "Modules      g m", "Keyboard       ?"} {
		prefix := "  "
		if u.focus == "nav" && u.navIndex == i {
			prefix = "> "
		}
		label := prefix + item
		if i == 0 && (u.screen == "fleet" || u.screen == "stack") || i == 1 && (u.screen == "modules" || u.screen == "module") {
			label = tuiAccent.Render(label)
		}
		lines = append(lines, label)
	}
	lines = append(lines, tuiMuted.Render(strings.Repeat(lipgloss.NormalBorder().Top, max(0, width))), tuiMuted.Render(" SHORTCUTS"),
		" /  Search", " :  Commands", " t  Team filter", " e  Environment", " f  Clear filters",
		"", tuiMuted.Render(" NAVIGATE"), " Tab  Cycle panes", " Left/Right  Panes", " j/k  Move/scroll", " b    Back", " R    Refresh",
		"", tuiMuted.Render(" SAFETY"), " Exact saved plan", " Server auth", " No silent retries")
	return strings.Join(lines, "\n")
}

func (u *terminalUI) mainContent(width, height int) (string, string) {
	switch u.screen {
	case "fleet":
		lines := []string{tuiMuted.Render(fmt.Sprintf("%d authorized matches | page %d", u.total, u.pageOffset/tuiPageSize+1))}
		query := u.query()
		if query == "" {
			query = "/ search across name, module, account, region and status"
		}
		lines = append(lines, tuiBlue.Render(u.line(query)), "")
		nameWidth := max(14, width-48)
		if width < 65 {
			nameWidth = max(12, width-22)
			lines = append(lines, tuiMuted.Render(fmt.Sprintf("  %-*s %s", nameWidth, "STACK", "STATUS")))
		} else {
			lines = append(lines, tuiMuted.Render(fmt.Sprintf("  %-*s %-13s %-10s %s", nameWidth, "STACK", "TEAM", "ENV", "STATUS")))
		}
		visible := max(1, height-6)
		start := max(0, u.selected-visible+1)
		for i := start; i < min(len(u.stacks), start+visible); i++ {
			stack := u.stacks[i]
			row := "  " + tuiFit(u.line(stack.Name), nameWidth) + " "
			if width >= 65 {
				row += tuiFit(u.line(stack.Team), 13) + " " + tuiFit(u.line(stack.Environment), 10) + " "
			}
			if i == u.selected {
				row = "> " + row[2:] + u.line(stack.Status)
				row = tuiSelect.Render(tuiFit(row, width))
			} else {
				row += tuiStatus(u.line(stack.Status))
			}
			lines = append(lines, row)
		}
		if len(u.stacks) == 0 {
			lines = append(lines, "", "  "+tuiAccent.Render("[ no matching stacks ]"),
				"  "+u.emptyMessage())
		}
		for len(lines) < height-1 {
			lines = append(lines, "")
		}
		lines = append(lines, tuiMuted.Render(fmt.Sprintf("%d-%d / %d   n next | N previous | f clear", min(u.total, u.pageOffset+1), min(u.total, u.pageOffset+len(u.stacks)), u.total)))
		return "STACKS / FLEET", strings.Join(lines, "\n")
	case "modules":
		lines := []string{tuiMuted.Render("Administrator-published catalog / Enter opens source and docs"), ""}
		visible := max(1, (height-3)/3)
		start := max(0, u.selected-visible+1)
		for i := start; i < min(len(u.modules), start+visible); i++ {
			module := u.modules[i]
			label := "  " + u.line(module.Name) + "  " + u.line(module.Release)
			if i == u.selected {
				label = tuiSelect.Render(tuiFit("> "+label[2:], width))
			} else {
				label = tuiAccent.Render(label)
			}
			lines = append(lines, label, "  "+tuiMuted.Render(u.line(module.Description)), "")
		}
		if len(u.modules) == 0 {
			lines = append(lines, u.emptyMessage())
		}
		return "MODULES / APPROVED CATALOG", strings.Join(lines, "\n")
	case "stack":
		title := "STACK"
		if u.stack != nil {
			title += " / " + u.line(u.stack.Name)
		}
		history := tuiAccent.Render("LATEST " + strings.ToUpper(u.kind))
		if !u.isLatest() {
			history = tuiWarn.Render("HISTORICAL / READ ONLY / L returns to latest")
		}
		tabs := []string{}
		for _, tab := range tuiTabs {
			if !u.tabAvailable(tab.name) {
				continue
			}
			style := tuiMuted
			if u.tab == tab.name {
				style = tuiAccent
			}
			label := style.Underline(true).Render(tab.label[:1]) + style.Render(tab.label[1:])
			if u.tab == tab.name {
				label = style.Render("[") + label + style.Render("]")
			}
			tabs = append(tabs, label)
		}
		lines := []string{history, strings.Join(tabs, "  "), ""}
		if u.tab == "changes" {
			lines[2] = tuiPlanSummary(u.run)
			resources := u.resources()
			label := fmt.Sprintf("%d changes | Enter inspect | / filter", len(resources))
			if len(resources) == 0 {
				label = "0 changes | / filter"
			}
			if u.resourceQuery != "" {
				label = "FILTER " + u.line(u.resourceQuery) + " | " + label
			}
			lines = append(lines, tuiBlue.Render(label))
			start, end, detailHeight := u.changeLayout(height)
			for i := start; i < end; i++ {
				resource := resources[i]
				symbol, _ := tuiPlanAction(resource.Actions)
				label := "  " + symbol + " " + u.line(resource.Address)
				if i == u.resourceIndex {
					label = "> " + label[2:]
					if u.focus == "list" {
						label = tuiSelect.Render(tuiFit(label, width))
					} else {
						label = tuiAccent.Render(label)
					}
				}
				lines = append(lines, label)
			}
			detailTitle, hint := "RESOURCE DETAIL / PREVIEW", "Enter to inspect selected resource"
			if len(resources) == 0 {
				detailTitle, hint = "RESOURCE DETAIL", "No resource selected"
			} else if u.focus == "detail" {
				detailTitle, hint = "RESOURCE DETAIL / ACTIVE", "Up/Down scroll | Esc/b resources"
			}
			detail := u.viewport.View() + "\n" + tuiMuted.Render(hint)
			lines = append(lines, tuiPanel(detailTitle, detail, width, detailHeight, u.focus == "detail"))
			return title, strings.Join(lines, "\n")
		}
		lines = append(lines, strings.Split(u.viewport.View(), "\n")...)
		return title, strings.Join(lines, "\n")
	case "module":
		return "MODULE / DOCUMENTATION", u.viewport.View()
	}
	return "WORKSPACE", ""
}

func (u *terminalUI) emptyMessage() string {
	if u.busy {
		return "Loading actual scoped API data..."
	}
	if u.message != "" {
		return "Data unavailable. Read the status below; R retries."
	}
	if u.query() != "" {
		return "Try a broader search or press f to clear filters."
	}
	return "No resources are published to your identity. Ask your administrator."
}

func (u *terminalUI) inspector(width int) string {
	var rows []string
	field := func(label, value string) {
		if value == "" {
			value = "Not published"
		}
		rows = append(rows, tuiMuted.Render(strings.ToUpper(label)), tuiWrap(u.safe(value), width), "")
	}
	stack := u.stack
	if u.screen == "fleet" && u.selected < len(u.stacks) {
		stack = &u.stacks[u.selected]
	}
	if stack != nil {
		field("Stack", stack.Name)
		rows = append(rows, tuiStatus(u.line(stack.Status)), "")
		field("Team / environment", stack.Team+" / "+stack.Environment)
		field("Module", stack.Module+" @ "+stack.Release)
		field("Engine", stack.Engine)
		field("Destination", stack.Account+" / "+stack.Region)
		field("Namespace", stack.Namespace)
		if u.run != nil && u.screen == "stack" {
			field("Selected run", u.run.ID)
			field("Review requester", u.run.ApprovalRequester())
			if !u.isLatest() {
				rows = append(rows, tuiWarn.Render("HISTORY IS READ ONLY"))
			} else if !u.unavailable && !u.busy {
				rows = append(rows, tuiMuted.Render("AVAILABLE ACTIONS"))
				if u.operate {
					rows = append(rows, "p plan / d drift")
				}
				if reviewRequestEligible(u.run) {
					rows = append(rows, "h request review")
				}
				if approvalEligible(u.run, u.subject) {
					rows = append(rows, "a approve exact plan")
				}
				if u.run.Capabilities != nil && u.run.Capabilities.Deny {
					rows = append(rows, "x deny exact plan")
				}
			}
		}
	} else if u.screen == "modules" && u.selected < len(u.modules) {
		module := u.modules[u.selected]
		field("Module", module.Name)
		field("Release", module.Release)
		field("Engines", strings.Join(module.Engines, ", "))
		field("Description", module.Description)
		rows = append(rows, tuiMuted.Render("Enter opens approved source"), tuiMuted.Render("and module documentation."))
	} else {
		field("Workspace", "Only API-authorized records are displayed.")
		field("Search", "Use team:NAME and env:NAME with free text. Filters execute on the server.")
		field("Command palette", "Press : or Ctrl-K. Type a few letters to fuzzy-match available commands.")
	}
	return strings.Join(rows, "\n")
}

func (u *terminalUI) resources() []platform.Change {
	if u.run == nil {
		return nil
	}
	var changes []platform.Change
	for _, change := range u.run.Changes {
		if strings.Contains(strings.ToLower(change.Address+" "+strings.Join(change.Actions, " ")), strings.ToLower(u.resourceQuery)) {
			changes = append(changes, change)
		}
	}
	return changes
}

func (u *terminalUI) changeLayout(height int) (start, end, detailHeight int) {
	count := len(u.resources())
	rows := min(count, min(5, max(1, height-8)))
	start = max(0, min(u.resourceIndex-rows/2, count-rows))
	end = start + rows
	detailHeight = max(4, height-4-rows)
	return
}

func (u *terminalUI) rebuildContent() {
	if u.screen == "stack" && !u.tabAvailable(u.tab) {
		u.tab, u.source = "run", nil
	}
	_, width, _, height := u.sizes()
	width = max(1, width-4)
	u.viewport.Width = width
	u.viewport.Height = max(1, height-5)
	var lines []string
	field := func(label, value string) {
		lines = append(lines, strings.ToUpper(label), "  "+value, "")
	}
	switch {
	case u.screen == "module" && u.module != nil:
		field("Module", u.module.Name+" @ "+u.module.Release)
		field("Description", u.module.Description)
		field("Engines", strings.Join(u.module.Engines, ", "))
		if u.module.Source != nil {
			field("Published source", u.module.Source.Location)
		}
		field("Documentation", u.module.Documentation)
		for _, file := range u.module.Files {
			field("Approved source / "+file.Name, file.Content)
		}
	case u.stack != nil:
		stack := u.stack
		switch u.tab {
		case "context":
			field("Stack / current configuration", stack.Name)
			field("Identity", stack.ID+" / "+stack.Namespace)
			field("Team / environment", stack.Team+" / "+stack.Environment)
			field("Destination", stack.Account+" / "+stack.Region)
			field("Approved module", stack.Module+" @ "+stack.Release+" / "+stack.Engine)
			field("Generation / observed", fmt.Sprintf("%d / %d", stack.Generation, stack.ObservedGeneration))
			field("Ownership", stack.Ownership)
			keys := make([]string, 0, len(stack.Inputs))
			for key := range stack.Inputs {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			lines = append(lines, "PUBLISHED INPUTS")
			for _, key := range keys {
				lines = append(lines, "  "+key+" = "+stack.Inputs[key])
			}
		case "run":
			if u.run == nil {
				lines = append(lines, "No run selected. Latest-view operators can request a plan with p.")
				break
			}
			run := u.run
			field("Outcome", run.Status+" / "+run.Kind)
			field("Run", run.ID)
			field("Executed", run.CreatedAt.Local().Format(time.RFC1123Z))
			field("Requester", run.RequestedBy)
			field("Review requester", run.ApprovalRequester())
			field("Approver", run.ApprovedBy)
			field("Reason", run.Reason)
			field("Failure category", run.FailureCategory)
			field("Saved plan digest", run.PlanDigest)
			if run.ApprovalExpires != nil {
				field("Review expires", run.ApprovalExpires.Local().Format(time.RFC1123Z))
			}
			lines = append(lines, "POLICY FINDINGS")
			if len(run.PolicyFindings) == 0 {
				lines = append(lines, "  No findings published for this run.")
			}
			for _, finding := range run.PolicyFindings {
				lines = append(lines, "  "+finding)
			}
		case "changes":
			width = max(1, width-4)
			u.viewport.Width = width
			_, _, detailHeight := u.changeLayout(height - 2)
			u.viewport.Height = max(1, detailHeight-3)
			changes := u.resources()
			if len(changes) == 0 {
				if u.focus == "detail" {
					u.focus = "list"
				}
				lines = append(lines, "No matching resource changes.", "An empty preview does not imply a missing or approved plan.")
				break
			}
			u.resourceIndex = max(0, min(u.resourceIndex, len(changes)-1))
			u.viewport.SetContent(u.resourcePlan(changes[u.resourceIndex], width))
			return
		case "logs":
			if u.logQuery != "" {
				lines = append(lines, "FILTERED LOGS / "+u.logQuery, "Non-matching lines are hidden. Press f to clear.", "")
			}
			for _, line := range u.lines {
				if strings.Contains(strings.ToLower(line), strings.ToLower(u.logQuery)) {
					lines = append(lines, line)
				}
			}
			if len(lines) == 0 {
				lines = append(lines, "No execution log lines available for this run.")
			}
		case "source":
			if u.source == nil {
				lines = append(lines, "Current manifest not loaded. Press s or R to fetch it.")
			} else {
				field("Current source ownership", u.source.Ownership)
				field("Source", u.source.Summary)
				for _, location := range u.source.Locations {
					field(location.Label, location.Location)
				}
				field("Current desired manifest", u.source.Manifest.Content)
			}
		}
	}
	content := tuiWrap(u.safe(strings.Join(lines, "\n")), width)
	u.viewport.SetContent(tuiInk.Render(content))
}

func (u *terminalUI) overlay() string {
	width := min(86, u.width-4)
	var title string
	var lines []string
	footer := "PgUp/PgDn scroll | Esc closes"
	switch u.mode {
	case "help":
		title = "KEYBOARD ATLAS / ?"
		lines = []string{
			"DISCOVER                          NAVIGATE",
			"/       Search stacks/resources   j/k, Up/Down   Move",
			"Ctrl-K  Fuzzy command palette      Enter          Open",
			":       Command palette           Left/Right     Focus pane",
			"t / e   Team / environment         Tab/Shift-Tab  Cycle panes",
			"f       Clear filters              g s / g m      Stacks / modules",
			"                                  b / Esc        Back",
			"", "INSPECT                           OPERATE / LATEST ONLY",
			"c/r/C/l/s Context/run/Changes/log/source",
			"History shows run/Changes/logs; c/s require latest.",
			"                                  p / d          Plan / drift",
			"[ / ]   Newer / older run          h              Request review",
			"L       Return to latest           a / x          Approve / deny",
			"D       Plans / drift history      R              Refresh",
			"n / N   Next / previous fleet page :q Enter       Quit",
			"PgUp/Dn Scroll detail              gg / G         First / last",
			"", "CHANGES / RESOURCE INSPECTION",
			"Up/Down selects a resource; Enter focuses its detail panel.",
			"In detail, Up/Down scrolls; Esc or b returns to resources.",
			"Plan: + create, ~ update, - destroy, -/+ or +/- replace.",
			"Unchanged published attributes are collapsed.",
			"", "Search: team:payments env:production cache",
			"Palette stack shortcuts cover the current results page.",
			"Decisions require an explicit exact-plan confirmation.",
			"Quit: :q then Enter, or Ctrl-C twice within 2 seconds.",
			"", "Esc or ? closes this atlas.",
		}
	case "palette":
		footer = "Up/Down selects | Enter runs | Esc cancels"
		title = "COMMAND / JUMP TO ANYTHING"
		u.input.Width = max(10, width-8)
		lines = append(lines, u.input.View(), tuiMuted.Render("Fuzzy commands + stacks on this results page"), "")
		items := u.palette()
		u.paletteIndex = min(u.paletteIndex, max(0, len(items)-1))
		visible := min(8, max(1, u.height-10))
		start := max(0, u.paletteIndex-visible+1)
		for i := start; i < min(len(items), start+visible); i++ {
			label := "  " + u.line(items[i].title)
			if i == u.paletteIndex {
				label = tuiSelect.Render(tuiFit("> "+label[2:], width-4))
			}
			lines = append(lines, label)
		}
		if len(items) == 0 {
			lines = append(lines, "No matching commands. Try a shorter query.")
		}
	case "action":
		title = "CONFIRM / NO AUTOMATIC APPROVAL"
		if u.action == nil {
			return ""
		}
		action := u.action
		lines = []string{
			tuiWarn.Render(strings.ToUpper(action.name)),
			"Stack: " + u.line(action.stackID),
			"Run:   " + u.line(action.runID),
		}
		if action.name != "plan" && action.name != "drift" {
			lines = append(lines, "", "EXACT SAVED PLAN", tuiWrap(u.line(action.digest), width-4))
		}
		if action.name == "request-review" {
			lines = append(lines, "", "This binds you as requester. It does NOT approve the plan.")
		}
		if action.confirm {
			lines = append(lines, "", tuiWrap("Comment: "+u.line(action.reason), width-4))
			footer = "Enter CONFIRMS | PgDn scroll | Esc cancels"
		} else {
			u.input.Width = max(10, width-8)
			lines = append(lines, "", "Optional review comment:", u.input.View())
			footer = "Enter continues | Esc cancels"
		}
	}
	lines = strings.Split(ansi.Hardwrap(strings.Join(lines, "\n"), width-4, true), "\n")
	visible := max(1, u.height-6)
	u.modalOffset = min(u.modalOffset, max(0, len(lines)-visible))
	if u.mode != "palette" {
		lines = lines[u.modalOffset:min(len(lines), u.modalOffset+visible)]
	}
	lines = append(lines, "", tuiWarn.Render(footer))
	content := strings.Join(lines, "\n")
	height := min(u.height-2, len(strings.Split(content, "\n"))+2)
	box := tuiPanel(title, content, width, height, true)
	return lipgloss.Place(u.width, u.height-1, lipgloss.Center, lipgloss.Center, box)
}

type tuiCommand struct {
	id, title string
	score     int
}

func (u *terminalUI) palette() []tuiCommand {
	if strings.TrimSpace(u.input.Value()) == "q" {
		return []tuiCommand{{id: "quit", title: "Quit terminal workspace                         :q Enter"}}
	}
	items := []tuiCommand{
		{id: "fleet", title: "Go to stacks / fleet                         g s"},
		{id: "modules", title: "Browse approved module catalog                g m"},
		{id: "search", title: "Search authorized stacks                       /"},
		{id: "refresh", title: "Refresh current API evidence                   R"},
		{id: "clear", title: "Clear all search filters                       f"},
		{id: "help", title: "Open keyboard atlas                            ?"},
		{id: "quit", title: "Quit terminal workspace                         :q Enter"},
	}
	if u.screen == "login" {
		items = []tuiCommand{{id: "quit", title: "Quit terminal workspace                         :q Enter"}}
		if !u.login.pending && u.login.issuer != "" {
			items = append(items, tuiCommand{id: "login", title: "Sign in through your identity provider          Enter"})
		}
		if u.login.pending && u.login.uri != "" {
			items = append(items, tuiCommand{id: "login-browser", title: "Open the verification URL in your browser       o"})
		}
	}
	if u.screen == "stack" {
		for _, tab := range tuiTabs {
			if u.tabAvailable(tab.name) {
				items = append(items, tuiCommand{id: "tab:" + tab.name, title: "Inspect " + tab.label + " (" + tab.key + ")"})
			}
		}
		items = append(items, tuiCommand{id: "latest", title: "Return to latest plan"}, tuiCommand{id: "back", title: "Back to fleet"})
		if u.isLatest() && !u.busy && !u.unavailable && !u.mutating {
			if u.operate {
				items = append(items, tuiCommand{id: "action:plan", title: "Request a new infrastructure plan"},
					tuiCommand{id: "action:drift", title: "Detect drift (read-only)"})
			}
			if reviewRequestEligible(u.run) {
				items = append(items, tuiCommand{id: "action:request-review", title: "Request independent review of exact plan"})
			}
			if approvalEligible(u.run, u.subject) {
				items = append(items, tuiCommand{id: "action:approve", title: "Approve exact saved plan"})
			}
			if u.run != nil && u.run.Capabilities != nil && u.run.Capabilities.Deny {
				items = append(items, tuiCommand{id: "action:deny", title: "Deny exact saved plan"})
			}
		}
	}
	for i, stack := range u.stacks {
		items = append(items, tuiCommand{id: fmt.Sprintf("stack:%d", i), title: "Stack: " + u.line(stack.Name+" / "+stack.Team+" / "+stack.Environment)})
	}
	var matches []tuiCommand
	for _, item := range items {
		score, matched := tuiFuzzy(u.input.Value(), item.title)
		if matched {
			item.score = score
			matches = append(matches, item)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool { return matches[i].score > matches[j].score })
	return matches
}

func tuiFuzzy(query, value string) (int, bool) {
	query, value = strings.ToLower(strings.TrimSpace(query)), strings.ToLower(value)
	if query == "" {
		return 0, true
	}
	if index := strings.Index(value, query); index >= 0 {
		return 10000 - index, true
	}
	score, cursor, previous := 0, 0, -2
	for _, char := range query {
		if char == ' ' {
			continue
		}
		index := strings.IndexRune(value[cursor:], char)
		if index < 0 {
			return 0, false
		}
		index += cursor
		score += 100 - index
		if index == previous+1 {
			score += 50
		}
		previous, cursor = index, index+1
	}
	return score, true
}

func (u *terminalUI) executePalette() tea.Cmd {
	items := u.palette()
	if u.paletteIndex >= len(items) {
		return nil
	}
	item := items[u.paletteIndex]
	u.mode = ""
	switch item.id {
	case "login":
		return u.loginKey("enter")
	case "login-browser":
		return u.loginKey("o")
	case "quit":
		return tea.Quit
	case "fleet", "modules":
		return u.navigate(item.id)
	case "refresh":
		return u.reload()
	case "search":
		u.beginInput("search", u.query())
	case "clear":
		u.text, u.team, u.environment, u.resourceQuery, u.logQuery = "", "", "", "", ""
		u.pageOffset, u.selected = 0, 0
		u.rebuildContent()
		return u.reload()
	case "help":
		u.mode = "help"
	case "back":
		return u.navigate("fleet")
	case "latest":
		u.message = ""
		u.pinnedRun, u.runPage, u.runIndex = "", 0, 0
		return u.reload()
	default:
		if strings.HasPrefix(item.id, "action:") {
			u.beginAction(strings.TrimPrefix(item.id, "action:"))
		} else if strings.HasPrefix(item.id, "stack:") {
			var index int
			if _, err := fmt.Sscanf(item.id, "stack:%d", &index); err == nil && index < len(u.stacks) {
				u.selected, u.screen = index, "fleet"
				return u.openSelected()
			}
		} else if strings.HasPrefix(item.id, "tab:") {
			return u.selectTab(strings.TrimPrefix(item.id, "tab:"))
		}
	}
	return nil
}
