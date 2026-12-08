package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform"
	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/integrations"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
	"github.com/galleybytes/infrakube/pkg/platform/web"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type config struct {
	Listen       string                          `json:"listen"`
	Development  bool                            `json:"development"`
	TLSCert      string                          `json:"tlsCert"`
	TLSKey       string                          `json:"tlsKey"`
	Execution    platform.ExecutionConfig        `json:"execution"`
	Access       access.Config                   `json:"access"`
	Policy       policy.Config                   `json:"policy"`
	Integrations integrations.Config             `json:"integrations"`
	Workspace    platform.WorkspaceInfo          `json:"workspace,omitempty"`
	StackSources map[string]platform.StackOrigin `json:"stackSources,omitempty"`
}

func main() {
	if err := run(); err != nil {
		slog.Error("infrakube stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return errors.New("usage: infrakube-platform serve|worker|migrate|fixture --config=PATH")
	}
	command := os.Args[1]
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	path := flags.String("config", "", "Administrator-owned configuration file")
	runID := flags.String("run", "", "Worker run identity")
	phase := flags.String("phase", "", "Worker phase")
	stackID := flags.String("stack", "", "Stack identity for an online guarded state backup")
	fixtureDirectory := flags.String("directory", "", "Read-only local demonstration chart directory")
	listen := flags.String("listen", ":8080", "Fixture listen address")
	if err := flags.Parse(os.Args[2:]); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if command == "restore-state" || (command == "backup-state" && *path == "") {
		key, err := base64.StdEncoding.DecodeString(os.Getenv("INFRAKUBE_ARTIFACT_KEY"))
		if err != nil {
			return err
		}
		if command == "backup-state" {
			return platform.BackupState(os.Stdout, *fixtureDirectory, key)
		}
		return platform.RestoreState(os.Stdin, *fixtureDirectory, key)
	}
	if command == "lab-identity-proxy" {
		upstream, _ := url.Parse("http://identity.infrakube-lab.svc.cluster.local:8080")
		server := &http.Server{Addr: "127.0.0.1:15556", Handler: httputil.NewSingleHostReverseProxy(upstream), ReadHeaderTimeout: 5 * time.Second}
		go func() { <-ctx.Done(); server.Close() }()
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
	if command == "fixture" {
		return fixture(ctx, *listen, *fixtureDirectory)
	}
	body, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	var cfg config
	decoder := json.NewDecoder(strings.NewReader(string(body)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return fmt.Errorf("invalid administrator configuration: %w", err)
	}
	if err := cfg.Execution.Validate(); err != nil {
		return err
	}
	if err := platform.ValidateDiscovery(cfg.Workspace, cfg.StackSources); err != nil {
		return err
	}
	if err := validateDeployment(cfg, os.Getenv("INFRAKUBE_DATABASE_URL")); err != nil {
		return err
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("INFRAKUBE_ARTIFACT_KEY"))
	if err != nil {
		return errors.New("INFRAKUBE_ARTIFACT_KEY must be a base64-encoded 32-byte key")
	}
	store, err := platform.OpenStore(ctx, os.Getenv("INFRAKUBE_DATABASE_URL"), key)
	if err != nil {
		return err
	}
	defer store.Close()
	if command == "diagnostics" {
		return store.ExportDiagnostics(ctx, *runID, *fixtureDirectory)
	}
	if command == "backup-state" {
		if *stackID == "" {
			return errors.New("guarded state backup requires --stack")
		}
		return store.BackupStackState(ctx, os.Stdout, *stackID, cfg.Execution, key)
	}
	authority, err := approvalContext(cfg.Access)
	if err != nil {
		return err
	}
	administration := &platform.Administration{Store: store, Config: cfg.Execution,
		Bindings: cfg.Access.Bindings, PlanPolicy: cfg.Policy, Authority: authority}
	if command == "migrate" {
		if err := store.Migrate(ctx); err != nil {
			return err
		}
		if err := administration.Initialize(ctx); err != nil {
			return err
		}
		for namespace, role := range cfg.Execution.WorkerDatabaseRoles {
			if err := store.ConfigureWorkerRole(ctx, role, namespace); err != nil {
				return err
			}
		}
		return nil
	}
	document, err := administration.Load(ctx)
	if err != nil {
		return err
	}
	if _, err := administration.Evaluator(document); err != nil {
		return err
	}
	check := administration.Check
	if command == "worker" {
		executor := &platform.Executor{Store: store, Config: cfg.Execution, Policy: check}
		executor.AuthorizeApproval = func(grant platform.ApprovalGrant, run platform.Run, stack platform.Stack) error {
			return administration.AuthorizeApproval(ctx, grant, run, stack)
		}
		executor.ResolveSecret = func(ctx context.Context, namespace string, ref platform.SecretKeyReference) (string, string, error) {
			cluster, err := rest.InClusterConfig()
			if err != nil {
				return "", "", err
			}
			kube, err := kubernetes.NewForConfig(cluster)
			if err != nil {
				return "", "", err
			}
			secret, err := kube.CoreV1().Secrets(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
			if err != nil {
				return "", "", err
			}
			value, ok := secret.Data[ref.Key]
			if !ok {
				return "", "", errors.New("secret key is missing")
			}
			return string(value), string(secret.UID) + ":" + secret.ResourceVersion, nil
		}
		return executor.Execute(ctx, *runID, *phase)
	}
	if command != "serve" {
		return errors.New("unknown command")
	}
	cfg.Access.ClientSecret = os.Getenv("INFRAKUBE_OIDC_CLIENT_SECRET")
	identity, err := access.New(ctx, cfg.Access)
	if err != nil {
		return err
	}
	// Suspend AI provider and research initialization as well as API access.
	integrationConfig := cfg.Integrations
	integrationConfig.AI.Enabled = false
	integrationConfig.Research.Enabled = false
	connectors, err := integrations.New(integrationConfig)
	if err != nil {
		return err
	}
	kubeconfig, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		return err
	}
	kube, err := kubernetes.NewForConfig(kubeconfig)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(kubeconfig)
	if err != nil {
		return err
	}
	server := &platform.Server{
		Store: store, Config: cfg.Execution, Policy: check, Web: web.Handler(), Auth: identity.Handler(),
		ApprovalContext: authority, Administration: administration,
		Workspace: cfg.Workspace, Sources: cfg.StackSources,
		Manifest: (&platform.GitOps{Store: store, Config: cfg.Execution, Kube: dyn}).Manifest,
		Authenticate: func(r *http.Request) (platform.Actor, error) {
			p, err := identity.Authenticate(r)
			return platform.Actor{Subject: p.Subject, Username: p.Username, Groups: p.Groups, ExpiresAt: p.ExpiresAt, CSRFToken: identity.CSRFToken(r)}, err
		},
		Authorize: func(actor platform.Actor, action string, stack platform.Stack, author ...string) bool {
			mapped := map[string]access.Action{"view": access.Read, "operate": access.Plan, "approve": access.Approve, "admin": access.Manage}
			permission, ok := mapped[action]
			return ok && identity.Authorize(access.Principal{Subject: actor.Subject, Groups: actor.Groups, ExpiresAt: actor.ExpiresAt},
				permission, stack.Team, stack.Namespace, author...) == nil
		},
	}
	scope := func(stack platform.Stack) integrations.Scope {
		return integrations.Scope{Stack: stack.ID, Team: stack.Team, Environment: stack.Environment}
	}
	queryMetrics := func(ctx context.Context, stack platform.Stack) (integrations.MetricsResponse, error) {
		now := time.Now().UTC()
		return connectors.QueryMetrics(ctx, integrations.MetricRequest{
			TemplateID: "cache-memory", Scope: scope(stack), Start: now.Add(-15 * time.Minute),
			End: now, Step: 15 * time.Second, Instant: true,
		})
	}
	server.Metrics = func(ctx context.Context, stack platform.Stack) (any, error) {
		return queryMetrics(ctx, stack)
	}
	server.RecoverySafe = func(ctx context.Context, run platform.Run, stack platform.Stack) error {
		pods, err := kube.CoreV1().Pods(stack.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "infrakube.io/run=" + run.ID})
		if err != nil {
			return err
		}
		for _, pod := range pods.Items {
			if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
				return errors.New("old worker pod has not reached a terminal phase")
			}
		}
		return nil
	}
	go (&platform.Scheduler{Store: store, Config: cfg.Execution, Kube: kube, CurrentPolicyDigest: func(ctx context.Context, module string) (string, error) {
		document, err := administration.Load(ctx)
		if err != nil {
			return "", err
		}
		return administration.PolicyDigest(document, module)
	}}).Loop(ctx)
	go (&platform.GitOps{Store: store, Config: cfg.Execution, Kube: dyn}).Loop(ctx)
	httpServer := &http.Server{Addr: cfg.Listen, Handler: server, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		<-ctx.Done()
		stop, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if err := httpServer.Shutdown(stop); err != nil {
			slog.Error("server shutdown failed", "error", err)
		}
	}()
	slog.Info("Infrakube listening", "address", cfg.Listen, "development", cfg.Development, "aiEnabled", cfg.Integrations.AI.Enabled)
	if cfg.Development {
		err = httpServer.ListenAndServe()
	} else {
		err = httpServer.ListenAndServeTLS(cfg.TLSCert, cfg.TLSKey)
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func approvalContext(cfg access.Config) (string, error) {
	bindings, err := access.BindingsDigest(cfg.Bindings)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal([]string{cfg.Issuer, cfg.ClientID, cfg.GroupsClaim, bindings})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

func validateDeployment(cfg config, databaseURL string) error {
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return errors.New("listen must be a host:port address")
	}
	ip := net.ParseIP(host)
	if cfg.Development {
		if ip == nil || !ip.IsLoopback() {
			return errors.New("development server must bind a literal loopback address")
		}
		return nil
	}
	if cfg.TLSCert == "" || cfg.TLSKey == "" || cfg.Access.AllowInsecureLoopback || cfg.Access.Local != nil {
		return errors.New("production requires TLS, verified OIDC and no local authentication")
	}
	dsn, err := url.Parse(databaseURL)
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") || dsn.Query().Get("sslmode") != "verify-full" {
		return errors.New("production database URL must use verified TLS with sslmode=verify-full")
	}
	parts := strings.Split(cfg.Execution.Image, "@sha256:")
	if len(parts) != 2 {
		return errors.New("production worker image must be pinned by digest")
	}
	pinned, err := hex.DecodeString(parts[1])
	if err != nil || len(pinned) != 32 {
		return errors.New("production worker image must contain a complete SHA-256 digest")
	}
	if cfg.Integrations.Metrics.AllowLocalHTTP || cfg.Integrations.AI.AllowLocalHTTP {
		return errors.New("production connectors cannot enable local HTTP")
	}
	if err := cfg.Integrations.Research.ValidateProduction(); err != nil {
		return err
	}
	for namespace := range cfg.Execution.Tenants {
		if cfg.Execution.WorkerDatabaseRoles[namespace] == "" {
			return errors.New("production requires a distinct scoped database role for every worker namespace")
		}
		destination := cfg.Execution.Destinations[namespace]
		if destination.Account == "" || destination.Environment == "" || destination.Region == "" {
			return errors.New("production requires administrator-owned destinations for every tenant namespace")
		}
	}
	return nil
}

func fixture(ctx context.Context, listen, directory string) error {
	if !filepath.IsAbs(directory) {
		return errors.New("fixture chart directory must be absolute")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		fmt.Fprintln(w, "# HELP infrakube_demo_cache_memory_ratio SYNTHETIC local demonstration, not measured Redis utilization")
		fmt.Fprintln(w, "# TYPE infrakube_demo_cache_memory_ratio gauge")
		fmt.Fprintln(w, `infrakube_demo_cache_memory_ratio{stack="catalog-cache",team="catalog",environment="production",provenance="synthetic-local-fixture"} 0.91`)
	})
	mux.Handle("/charts/", http.StripPrefix("/charts/", http.FileServer(http.Dir(directory))))
	server := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); server.Close() }()
	err := server.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
