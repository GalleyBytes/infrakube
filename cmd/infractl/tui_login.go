package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type tuiLoginState struct {
	options                    options
	issuer, clientID           string
	sessionOnly, pending       bool
	sequence                   uint64
	cancel                     context.CancelFunc
	uri, code, notice, failure string
	expires                    time.Time
	scroll                     int
}

type tuiLoginCode struct {
	sequence  uint64
	uri, code string
	expires   int
}

type tuiIdentity struct {
	Subject, Username string
}

type tuiLoginResult struct {
	sequence uint64
	client   *client
	identity tuiIdentity
	err      error
}

type tuiBrowserResult struct {
	sequence uint64
	err      error
}

func isUnauthorized(err error) bool {
	var failure *apiError
	return errors.As(err, &failure) && failure.status == http.StatusUnauthorized
}

func (u *terminalUI) requireLogin(notice string) {
	if u.cancelLoad != nil {
		u.cancelLoad()
	}
	if u.login.cancel != nil {
		u.login.cancel()
	}
	u.sequence++
	u.searchSequence++
	u.login.sequence++
	u.login.pending = false
	u.login.uri, u.login.code, u.login.failure = "", "", ""
	u.login.notice = notice
	u.login.expires = time.Time{}
	u.login.scroll = 0
	u.screen, u.focus, u.mode, u.jump = "login", "list", "", ""
	u.busy, u.mutating, u.unavailable = false, false, true
	u.action, u.stack, u.run, u.module, u.source = nil, nil, nil, nil, nil
	u.stacks, u.runs, u.modules, u.lines = nil, nil, nil, nil
	u.subject, u.username, u.message = "", "", ""
	u.text, u.team, u.environment, u.resourceQuery, u.logQuery = "", "", "", "", ""
	u.selected, u.pageOffset, u.runPage, u.runIndex, u.total, u.runTotal = 0, 0, 0, 0, 0, 0
	u.latestRun, u.pinnedRun, u.kind, u.tab = "", "", "plan", "context"
	u.operate, u.hasMore, u.runsMore = false, false, false
	u.viewport.SetContent("")
}

func (u *terminalUI) loginKey(key string) tea.Cmd {
	_, pageHeight, _ := u.loginLayout()
	switch key {
	case "pgdown", "ctrl+d":
		u.login.scroll += max(1, pageHeight-1)
	case "pgup", "ctrl+u":
		u.login.scroll = max(0, u.login.scroll-max(1, pageHeight-1))
	case "j", "down":
		u.login.scroll++
	case "k", "up":
		u.login.scroll = max(0, u.login.scroll-1)
	case "enter", "R":
		if !u.login.pending {
			return u.startLogin()
		}
	case "esc":
		if u.login.cancel != nil {
			u.login.cancel()
		}
		u.login.sequence++
		u.login.pending = false
		u.login.uri, u.login.code, u.login.failure = "", "", ""
		u.login.expires = time.Time{}
		u.login.scroll = 0
		u.login.notice = "Sign-in canceled. Press Enter to try again."
	case ":", "ctrl+k":
		u.beginInput("palette", "")
	case "o":
		if u.login.pending && u.login.uri != "" {
			sequence, uri, ctx := u.login.sequence, u.login.uri, u.ctx
			return func() tea.Msg {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				return tuiBrowserResult{sequence, launchBrowser(ctx, uri)}
			}
		}
	}
	return nil
}

func (u *terminalUI) startLogin() tea.Cmd {
	if u.login.pending {
		return nil
	}
	if u.login.issuer == "" {
		u.login.failure = "No OIDC issuer configured. Obtain the issuer URL and client ID from your administrator."
		return nil
	}
	u.login.sequence++
	u.login.pending, u.login.failure, u.login.notice = true, "", ""
	u.login.scroll = 0
	u.login.uri, u.login.code = "", ""
	ctx, cancel := context.WithCancel(u.ctx)
	u.login.cancel = cancel
	cfg, c := u.login, u.c
	progress := make(chan tuiLoginCode, 1)
	authorize := func() tea.Msg {
		defer close(progress)
		fail := func(err error) tea.Msg { return tuiLoginResult{sequence: cfg.sequence, err: err} }
		var previous string
		if !cfg.sessionOnly {
			var err error
			previous, err = readToken(cfg.options.config)
			if err != nil && !os.IsNotExist(err) {
				return fail(errors.New("Cannot read the protected token file. Fix its permissions or select another --config file."))
			}
		}
		token, err := deviceLogin(ctx, cfg.issuer, cfg.clientID, cfg.options.allowHTTP, cfg.options.issuerCAData,
			func(uri, code string, expires int) {
				select {
				case progress <- tuiLoginCode{cfg.sequence, uri, code, expires}:
				case <-ctx.Done():
				}
			}, waitContext)
		if err != nil {
			return fail(err)
		}
		candidate, raw, err := verifyLogin(ctx, c, token)
		if err != nil {
			return fail(err)
		}
		var identity tuiIdentity
		if json.Unmarshal(raw, &identity) != nil {
			return fail(errors.New("Platform returned an invalid identity; no token saved."))
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if !cfg.sessionOnly {
			if err := saveTUILoginToken(ctx, cfg.options.config, token, previous); err != nil {
				return fail(err)
			}
		}
		return tuiLoginResult{sequence: cfg.sequence, client: candidate, identity: identity}
	}
	return tea.Batch(authorize, func() tea.Msg {
		select {
		case code, ok := <-progress:
			if ok {
				return code
			}
		case <-ctx.Done():
		}
		return nil
	})
}

func (u *terminalUI) finishLogin(result tuiLoginResult) tea.Cmd {
	if result.sequence != u.login.sequence || !u.login.pending {
		return nil
	}
	if u.login.cancel != nil {
		u.login.cancel()
	}
	u.login.pending = false
	u.login.scroll = 0
	u.login.uri, u.login.code = "", ""
	if result.err != nil {
		u.login.failure = u.safe(result.err.Error())
		return nil
	}
	u.c, u.subject, u.username = result.client, result.identity.Subject, result.identity.Username
	u.screen, u.focus, u.unavailable = "fleet", "list", false
	u.message = "Signed in. Verified token saved securely."
	if u.login.sessionOnly {
		u.message = "Signed in for this TUI session. INFRAKUBE_TOKEN in your environment is unchanged."
	}
	return u.reload()
}

func saveTUILoginToken(ctx context.Context, path, token, previous string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if previous == "" {
		return saveToken(path, token)
	}
	dir := filepath.Dir(path)
	parent, err := os.Lstat(dir)
	if err != nil || !parent.IsDir() || parent.Mode()&os.ModeSymlink != 0 || parent.Mode().Perm()&0077 != 0 {
		return errors.New("Token directory must be a non-symlink directory with mode 0700.")
	}
	file, err := os.CreateTemp(dir, ".token-")
	if err != nil {
		return errors.New("Cannot create a protected replacement token.")
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.WriteString(token + "\n"); err != nil {
		return errors.New("Cannot write the replacement token.")
	}
	if err := file.Sync(); err != nil {
		return errors.New("Cannot sync the replacement token.")
	}
	if err := file.Close(); err != nil {
		return errors.New("Cannot close the replacement token.")
	}
	current, err := readToken(path)
	if err != nil || current != previous {
		return errors.New("Saved token changed during sign-in; it was not replaced. Retry after checking the configured token file.")
	}
	parentNow, err := os.Lstat(dir)
	if err != nil || !os.SameFile(parent, parentNow) || parentNow.Mode()&os.ModeSymlink != 0 || parentNow.Mode().Perm()&0077 != 0 {
		return errors.New("Protected token directory changed during sign-in; no token saved.")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return errors.New("Cannot replace the protected token file.")
	}
	return nil
}

func (u *terminalUI) loginLayout() (width, bodyHeight int, branded bool) {
	width = min(78, u.width-4)
	branded = width >= 68 && u.height >= 28
	headerHeight := 3
	if branded {
		headerHeight += 5
	}
	bodyHeight = max(1, u.height-headerHeight-7)
	return
}

func (u *terminalUI) loginView() string {
	cardWidth, pageHeight, branded := u.loginLayout()
	width := cardWidth - 4
	center := func(value string) string {
		return lipgloss.PlaceHorizontal(width, lipgloss.Center, ansi.Wrap(value, width, ""))
	}
	var header []string
	if branded {
		brand := strings.Join([]string{
			"     _____     I N F R A K U B E",
			"    /____/|    INFRASTRUCTURE WORKSPACE",
			"   |    | /",
			"   |____|/",
		}, "\n")
		header = append(header, strings.Split(center(tuiAccent.Render(brand)), "\n")...)
		header = append(header, "")
	}
	header = append(header, center(tuiAccent.Render("SIGN IN TO YOUR WORKSPACE")),
		center(tuiMuted.Render(ansi.Truncate("Platform: "+u.line(u.c.base.String()), width, "..."))), "")

	var lines []string
	if u.login.notice != "" {
		lines = append(lines, tuiBlue.Render(u.safe(u.login.notice)), "")
	}
	if u.login.failure != "" {
		lines = append(lines, tuiBad.Render("SIGN-IN NEEDS ATTENTION"), tuiBad.Render(u.safe(u.login.failure)), "")
	}
	primary := tuiMuted.Render("Esc cancel")
	switch {
	case u.login.issuer == "":
		lines = append(lines, "Configure this client with administrator-provided settings:", "",
			tuiBlue.Render("infractl configure --url PLATFORM_ORIGIN \\\n  --issuer ISSUER_URL --client-id CLIENT_ID"), "",
			tuiMuted.Render("Existing settings are not overwritten: edit their issuer and clientId, or select another --client-config file."), "",
			tuiMuted.Render("Add administrator-provided CA certificates for private HTTPS. Browser dashboard cookies are not terminal credentials."))
	case u.login.pending && u.login.uri != "":
		lines = append(lines, center(tuiMuted.Render("ENTER THIS PUBLIC CODE")),
			center(tuiSelect.Padding(0, 2).Render(u.line(u.login.code))), "",
			tuiMuted.Render("OPEN THIS URL IN YOUR BROWSER"), tuiBlue.Render(u.safe(u.login.uri)), "",
			center(tuiMuted.Render("Waiting for authorization; expires at "+u.login.expires.Format("15:04:05")+".")))
		primary = tuiSelect.Render(" o ") + tuiAccent.Render(" Open browser") + tuiMuted.Render("   Esc cancel")
	case u.login.pending:
		lines = append(lines, center(tuiMuted.Render("CONNECTING TO YOUR IDENTITY PROVIDER")), "",
			center("Starting secure device authorization..."), "",
			center(tuiMuted.Render("Your browser will handle identity verification.")))
	default:
		lines = append(lines, "Your password stays in the browser, never in the terminal.", "", tuiMuted.Render("CREDENTIAL STORAGE"))
		action := " Sign in + save"
		if u.login.sessionOnly {
			lines = append(lines, "INFRAKUBE_TOKEN is set: sign-in applies to this session only.")
			action = " Sign in"
		} else {
			lines = append(lines, "Enter authorizes saving the verified token, replacing an existing protected token at this location.",
				tuiMuted.Render("Token file: "+u.line(u.login.options.config)))
		}
		primary = tuiSelect.Render(" Enter ") + tuiAccent.Render(action) + tuiMuted.Render("   Esc cancel")
	}
	lines = strings.Split(ansi.Wrap(strings.Join(lines, "\n"), width, ""), "\n")
	visible := min(pageHeight, len(lines))
	u.login.scroll = min(max(0, u.login.scroll), len(lines)-visible)
	footer := ":q Enter quit"
	if len(lines) > visible {
		footer = "PgUp/PgDn scroll   " + footer
	}
	footer = tuiMuted.Render(footer)
	if u.quitArmed() {
		footer = tuiWarn.Render("Press Ctrl-C again to quit.")
	}
	content := append(header, lines[u.login.scroll:u.login.scroll+visible]...)
	content = append(content, tuiMuted.Render(strings.Repeat(lipgloss.NormalBorder().Top, width)), center(primary), center(footer))
	box := tuiPanel("INFRAKUBE / SIGN IN", strings.Join(content, "\n"), cardWidth, len(content)+2, true)
	return lipgloss.Place(u.width, u.height-1, lipgloss.Center, lipgloss.Center, box)
}
