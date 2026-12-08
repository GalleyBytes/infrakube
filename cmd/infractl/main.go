package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"unicode/utf16"

	"github.com/galleybytes/infrakube/pkg/platform"
)

const usage = `infractl - scoped Infrakube platform client

Global flags (anywhere): --url ORIGIN --config TOKEN_FILE --client-config SETTINGS_FILE
  --certificate-authority CA_PEM --issuer-certificate-authority CA_PEM --allow-http --json
Environment: INFRAKUBE_URL (default https://localhost:8443), INFRAKUBE_TOKEN,
  INFRAKUBE_CLIENT_CONFIG (default ~/.config/infrakube/config.json on macOS/Linux)
  XDG_CONFIG_HOME overrides ~/.config; Windows uses %AppData%/infrakube.
  The separate login token defaults to the same directory, in a file named token.
Tokens are accepted only from the environment or a protected file, never arguments.

Commands:
  configure --url ORIGIN [--issuer URL --client-id ID]
    [--certificate-authority CA_PEM] [--issuer-certificate-authority CA_PEM]
  login [--open] [--issuer URL --client-id ID | --token-file FILE]
  stacks list
  stacks get ID
  runs create --stack ID --kind plan|drift
  runs get ID
  request-review RUN_ID --digest SHA256 [--reason TEXT]
  approve RUN_ID --digest SHA256 [--reason TEXT]
  deny RUN_ID --digest SHA256 [--reason TEXT]
  logs RUN_ID
  audit [--stack ID]                 (administrators only)
  modules
  metrics --stack ID
  tui

Configure once to save endpoint/login settings and embed administrator-provided CA
certificates, like kubeconfig. System CAs remain trusted. Never trust a certificate
downloaded from an unverified endpoint. Browser/OS trust is configured separately.
Existing settings are not overwritten; edit them or select another --client-config.
Login uses OIDC device authorization when an issuer is configured or supplied.
Client ID: --client-id or INFRAKUBE_CLIENT_ID (default infrakube).
Without an issuer, login displays the platform's browser OIDC URL.
An issued user token can also be imported with login --token-file FILE.
HTTP development requires --allow-http and a loopback host. TLS is always verified.
`

type options struct {
	url, config                        string
	clientConfig, caFile, issuerCAFile string
	issuer, clientID                   string
	caData, issuerCAData               []byte
	allowHTTP                          bool
	json                               bool
}

func globals(args []string) (options, []string, error) {
	o := options{url: os.Getenv("INFRAKUBE_URL"), clientConfig: os.Getenv("INFRAKUBE_CLIENT_CONFIG")}
	var rest []string
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		switch name {
		case "--json", "--allow-http":
			if hasValue {
				return o, nil, fmt.Errorf("%s does not take a value", name)
			}
			if name == "--json" {
				o.json = true
			} else {
				o.allowHTTP = true
			}
		case "--url", "--config", "--client-config", "--certificate-authority", "--issuer-certificate-authority":
			if !hasValue {
				i++
				if i >= len(args) {
					return o, nil, fmt.Errorf("%s requires a value", name)
				}
				value = args[i]
			}
			if value == "" {
				return o, nil, fmt.Errorf("%s requires a value", name)
			}
			switch name {
			case "--url":
				o.url = value
			case "--config":
				o.config = value
			case "--client-config":
				o.clientConfig = value
			case "--certificate-authority":
				o.caFile = value
			case "--issuer-certificate-authority":
				o.issuerCAFile = value
			}
		default:
			rest = append(rest, args[i])
		}
	}
	return o, rest, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		// JSON mode also applies to errors, for scripts consuming either stream.
		jsonMode := false
		for _, arg := range os.Args[1:] {
			jsonMode = jsonMode || arg == "--json"
		}
		if jsonMode {
			_ = writeJSON(os.Stderr, map[string]string{"error": terminalText(err.Error())})
		} else {
			fmt.Fprintln(os.Stderr, "infractl:", terminalText(err.Error()))
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in *os.File, out io.Writer) error {
	o, args, err := globals(args)
	if err != nil {
		return err
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		if o.json {
			return writeJSON(out, map[string]string{"help": usage})
		}
		_, err := io.WriteString(out, usage)
		return err
	}
	o, err = loadClientOptions(o, args[0] == "configure")
	if err != nil {
		return err
	}
	if args[0] == "configure" {
		return configure(o, args[1:], out)
	}
	if o.config == "" {
		o.config, err = defaultConfig()
		if err != nil {
			return err
		}
	}
	token := os.Getenv("INFRAKUBE_TOKEN")
	if token == "" {
		token, err = readToken(o.config)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	c, err := newClient(o.url, token, o.allowHTTP)
	if err != nil {
		return err
	}
	if err := c.trustCA(o.caData); err != nil {
		return err
	}
	if args[0] == "login" {
		return login(ctx, c, o, args[1:], out)
	}
	if args[0] == "tui" {
		if len(args) != 1 || o.json {
			return errors.New("tui accepts no command flags and cannot use --json")
		}
		file, ok := out.(*os.File)
		if !ok {
			return errors.New("tui requires a terminal on stdin and stdout")
		}
		return runTUI(ctx, c, o, in, file)
	}
	if c.token == "" {
		return errors.New("authentication required; use login or INFRAKUBE_TOKEN")
	}
	method, path, body, err := command(args)
	if err != nil {
		return err
	}
	if args[0] == "request-review" {
		b, err := c.request(ctx, http.MethodGet, strings.TrimSuffix(path, "/request-review"), nil)
		if err != nil {
			return err
		}
		var selected platform.Run
		if err := json.Unmarshal(b, &selected); err != nil {
			return errors.New("could not read the selected run")
		}
		if !reviewRequestEligible(&selected) || selected.PlanDigest != body.(platform.DecisionRequest).PlanDigest {
			return errors.New("request-review requires the exact digest of an unclaimed AwaitingApproval kubernetes-manifest run")
		}
	}
	b, err := c.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	return render(out, b, o.json)
}

func parseFlags(name string, args []string, setup func(*flag.FlagSet)) ([]string, error) {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	setup(f)
	// Standard flag parsing stops at a positional argument; move positionals to
	// the end so documented commands also accept RUN_ID before their flags.
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		if strings.HasPrefix(args[i], "-") {
			flags = append(flags, args[i])
			if !strings.Contains(args[i], "=") {
				key := strings.TrimLeft(args[i], "-")
				if def := f.Lookup(key); def != nil {
					isBool := false
					if b, ok := def.Value.(interface{ IsBoolFlag() bool }); ok {
						isBool = b.IsBoolFlag()
					}
					if !isBool && i+1 < len(args) {
						i++
						flags = append(flags, args[i])
					}
				}
			}
		} else {
			positional = append(positional, args[i])
		}
	}
	if err := f.Parse(append(flags, positional...)); err != nil {
		// The flag package includes unknown flag text in errors. Do not echo it:
		// a mistakenly supplied credential must never become diagnostic output.
		return nil, errors.New("invalid command flags; run infractl help")
	}
	return f.Args(), nil
}

func identifier(s string) (string, error) {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\?#%") {
		return "", errors.New("a nonempty resource ID without path separators is required")
	}
	return url.PathEscape(s), nil
}

func command(args []string) (string, string, any, error) {
	var stack, kind, digest, reason, purpose, runID string
	cmd := args[0]
	rest := args[1:]
	if cmd == "stacks" || cmd == "runs" {
		if len(rest) == 0 {
			return "", "", nil, errors.New("expected list, get, or create; run infractl help")
		}
		cmd += " " + rest[0]
		rest = rest[1:]
	}
	pos, err := parseFlags(cmd, rest, func(f *flag.FlagSet) {
		switch cmd {
		case "runs create":
			f.StringVar(&stack, "stack", "", "")
			f.StringVar(&kind, "kind", "", "")
		case "request-review", "approve", "deny":
			f.StringVar(&digest, "digest", "", "")
			f.StringVar(&reason, "reason", "", "")
		case "audit", "metrics", "analyze":
			f.StringVar(&stack, "stack", "", "")
			if cmd == "analyze" {
				f.StringVar(&purpose, "purpose", "", "")
				f.StringVar(&runID, "run", "", "")
			}
		}
	})
	fail := func() (string, string, any, error) {
		return "", "", nil, errors.New("invalid command or arguments; run infractl help")
	}
	if err != nil {
		return "", "", nil, err
	}
	method, path := http.MethodGet, ""
	var body any
	switch cmd {
	case "stacks list", "modules", "audit":
		if len(pos) != 0 {
			return fail()
		}
		switch cmd {
		case "stacks list":
			path = "/api/v1/stacks"
		case "modules":
			path = "/api/v1/modules"
		case "audit":
			path = "/api/v1/audit"
			if stack != "" {
				path += "?stack=" + url.QueryEscape(stack)
			}
		}
	case "stacks get", "runs get", "logs", "request-review", "approve", "deny":
		if len(pos) != 1 {
			return fail()
		}
		id, err := identifier(pos[0])
		if err != nil {
			return "", "", nil, err
		}
		path = "/api/v1/runs/" + id
		switch cmd {
		case "stacks get":
			path = "/api/v1/stacks/" + id
		case "logs":
			path += "/logs"
		case "request-review", "approve", "deny":
			raw := strings.TrimPrefix(digest, "sha256:")
			reason = strings.TrimSpace(reason)
			if !validPlanDigest(digest) || len(reason) > 1024 {
				return "", "", nil, errors.New("review or decision requires --digest SHA256; optional --reason must not exceed 1024 bytes")
			}
			method, path, body = http.MethodPost, path+"/"+cmd, platform.DecisionRequest{PlanDigest: raw, Reason: reason}
		}
	case "runs create", "metrics", "analyze":
		if len(pos) != 0 {
			return fail()
		}
		id, err := identifier(stack)
		if err != nil {
			return "", "", nil, err
		}
		path = "/api/v1/stacks/" + id
		switch cmd {
		case "runs create":
			if kind != "plan" && kind != "drift" {
				return "", "", nil, errors.New("--kind must be plan or drift")
			}
			method, path, body = http.MethodPost, path+"/runs", platform.CreateRunRequest{Kind: kind}
		case "metrics":
			path += "/metrics"
		case "analyze":
			if purpose != "sizing" && purpose != "plan-review" && purpose != "troubleshooting" {
				return "", "", nil, errors.New("--purpose must be sizing, plan-review, or troubleshooting")
			}
			method, path = http.MethodPost, path+"/analyze"
			body = struct {
				Purpose string `json:"purpose"`
				RunID   string `json:"runId,omitempty"`
			}{purpose, runID}
		}
	default:
		return fail()
	}
	return method, path, body, nil
}

func render(out io.Writer, b json.RawMessage, asJSON bool) error {
	var value any
	if err := json.Unmarshal(b, &value); err != nil {
		return err
	}
	if asJSON {
		return writeJSON(out, value)
	}
	var stacks []platform.Stack
	var records []map[string]any
	if json.Unmarshal(b, &records) == nil && len(records) > 0 && records[0]["environment"] != nil && json.Unmarshal(b, &stacks) == nil {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "ID\tNAME\tTEAM\tENVIRONMENT\tSTATUS\tLATEST RUN")
		for _, s := range stacks {
			cell := func(s string) string {
				return strings.NewReplacer("\n", " ", "\t", " ").Replace(terminalText(s))
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", cell(s.ID), cell(s.Name), cell(s.Team), cell(s.Environment), cell(s.Status), cell(s.LatestRun))
		}
		return w.Flush()
	}
	pretty, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, terminalText(string(pretty)))
	return err
}

func writeJSON(out io.Writer, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var ascii strings.Builder
	for _, r := range string(b) {
		switch {
		case r <= 127:
			ascii.WriteByte(byte(r))
		case r <= 0xffff:
			fmt.Fprintf(&ascii, `\u%04x`, r)
		default:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&ascii, `\u%04x\u%04x`, high, low)
		}
	}
	ascii.WriteByte('\n')
	_, err = io.WriteString(out, ascii.String())
	return err
}

func loginDefaults(o options) (string, string) {
	issuer := os.Getenv("INFRAKUBE_ISSUER")
	if issuer == "" {
		issuer = o.issuer
	}
	clientID := os.Getenv("INFRAKUBE_CLIENT_ID")
	if clientID == "" {
		clientID = os.Getenv("CLIENT_ID")
	}
	if clientID == "" {
		clientID = o.clientID
	}
	if clientID == "" {
		clientID = "infrakube"
	}
	return issuer, clientID
}

func login(ctx context.Context, c *client, o options, args []string, out io.Writer) error {
	var source string
	var open bool
	issuer, clientID := loginDefaults(o)
	pos, err := parseFlags("login", args, func(f *flag.FlagSet) {
		f.StringVar(&source, "token-file", "", "")
		f.BoolVar(&open, "open", false, "")
		f.StringVar(&issuer, "issuer", issuer, "")
		f.StringVar(&clientID, "client-id", clientID, "")
	})
	if err != nil || len(pos) != 0 {
		return errors.New("login accepts --open, --issuer URL, --client-id ID, or --token-file FILE")
	}
	if source != "" {
		token, err := readToken(source)
		if err != nil {
			return errors.New("cannot import token: file must exist, contain one token, and have mode 0600")
		}
		return persistLogin(ctx, c, o, token, out)
	}
	if issuer != "" {
		progress := out
		if o.json {
			progress = os.Stderr
		}
		token, err := deviceLogin(ctx, issuer, clientID, o.allowHTTP, o.issuerCAData, func(uri, code string, expires int) {
			deviceInstructions(progress, o.json, uri, code, expires)
			if open {
				if err := launchBrowser(ctx, uri); err != nil && !o.json {
					fmt.Fprintln(progress, "Browser could not be opened; visit the displayed URL manually.")
				}
			}
		}, waitContext)
		if err != nil {
			return err
		}
		return persistLogin(ctx, c, o, token, out)
	}
	loginURL := c.base.String() + "/auth/login"
	message := "This URL signs in to the dashboard, not the CLI. Configure CLI access once with infractl configure --url PLATFORM_ORIGIN --issuer ISSUER_URL --client-id CLIENT_ID, then run infractl login --open. For a private CA, add --certificate-authority CA.pem and --issuer-certificate-authority IDP_CA.pem using administrator-provided certificates. An issued user bearer token can also be imported with login --token-file FILE. No CLI token has been saved."
	if open {
		if err := launchBrowser(ctx, loginURL); err != nil {
			message = "Browser could not be opened; visit the login URL manually. " + message
		}
	}
	if o.json {
		return writeJSON(out, map[string]any{"loginUrl": loginURL, "authenticated": false, "message": message})
	}
	_, err = fmt.Fprintln(out, loginURL+"\n"+message)
	return err
}

func persistLogin(ctx context.Context, c *client, o options, token string, out io.Writer) error {
	_, me, err := verifyLogin(ctx, c, token)
	if err != nil {
		return err
	}
	if err := saveToken(o.config, token); err != nil {
		return err
	}
	return render(out, me, o.json)
}

func verifyLogin(ctx context.Context, c *client, token string) (*client, json.RawMessage, error) {
	candidate := *c
	candidate.token = token
	me, err := candidate.request(ctx, http.MethodGet, "/api/v1/me", nil)
	if err != nil {
		return nil, nil, err
	}
	var identity struct {
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal(me, &identity); err != nil || identity.Subject == "" {
		return nil, nil, errors.New("token was not saved: identity response did not contain a subject")
	}
	return &candidate, me, nil
}

func launchBrowser(ctx context.Context, loginURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "open", loginURL)
	case "windows":
		cmd = exec.CommandContext(ctx, "rundll32", "url.dll,FileProtocolHandler", loginURL)
	default:
		cmd = exec.CommandContext(ctx, "xdg-open", loginURL)
	}
	return cmd.Run()
}
