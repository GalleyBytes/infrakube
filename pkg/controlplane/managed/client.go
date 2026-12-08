package managed

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"sync"
	"time"

	controlplanev1alpha1 "github.com/galleybytes/infrakube/pkg/controlplane/proto/v1alpha1"
	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

type Client struct {
	cfg    Config
	log    logr.Logger
	lease  string
	client controlplanev1alpha1.ManagedControlPlaneClient
	mu     sync.RWMutex
	kube   ctrlclient.Client
}

type ResourceEvent struct {
	Namespace  string
	Name       string
	Kind       string
	APIVersion string
	Generation string
	Phase      string
	Message    string
	Labels     map[string]string
}

type TaskEvent struct {
	Namespace    string
	ResourceName string
	Generation   string
	TaskName     string
	TaskPodUID   string
	Rerun        string
	Phase        string
	Message      string
}

type ApprovalCheckpoint struct {
	Namespace      string
	ResourceName   string
	Generation     string
	TaskPodName    string
	TaskPodUID     string
	ApprovalNeeded bool
	Approved       bool
	Approver       string
	DecisionReason string
}

func NewClient(cfg Config, log logr.Logger, kubeClient ctrlclient.Client) *Client {
	return &Client{
		cfg:  cfg.Normalized(),
		log:  log,
		kube: kubeClient,
	}
}

func (c *Client) Start(ctx context.Context) error {
	if !c.cfg.Enabled {
		return nil
	}

	retryDelay := 5 * time.Second
	for {
		if err := c.connectAndRun(ctx); err != nil && ctx.Err() == nil {
			c.log.Error(err, "managed control plane connection failed")
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retryDelay):
		}
	}
}

func (c *Client) connectAndRun(ctx context.Context) error {
	transportCredentials, err := c.transportCredentials()
	if err != nil {
		return err
	}

	conn, err := grpc.DialContext(
		ctx,
		c.cfg.Address,
		grpc.WithTransportCredentials(transportCredentials),
		grpc.WithUnaryInterceptor(c.unaryAuthInterceptor),
	)
	if err != nil {
		return fmt.Errorf("dial control plane: %w", err)
	}
	defer conn.Close()

	c.client = controlplanev1alpha1.NewManagedControlPlaneClient(conn)

	registerResp, err := c.client.RegisterAgent(ctx, &controlplanev1alpha1.RegisterAgentRequest{
		Agent: &controlplanev1alpha1.AgentMetadata{
			AgentId:      c.cfg.AgentID,
			ClusterName:  c.cfg.ClusterName,
			Namespace:    c.cfg.Namespace,
			PodName:      c.cfg.PodName,
			Version:      BuildVersion(),
			Capabilities: []string{"terraform", "tofu", "managed-mode", "approval-events"},
		},
	})
	if err != nil {
		return fmt.Errorf("register agent: %w", err)
	}

	c.lease = registerResp.GetLeaseId()
	c.setConnection(c.client, c.lease)
	interval := c.cfg.HeartbeatInterval
	if seconds := registerResp.GetHeartbeatIntervalSeconds(); seconds > 0 {
		interval = time.Duration(seconds) * time.Second
	}

	c.log.Info("registered with control plane", "agentID", c.cfg.AgentID, "cluster", c.cfg.ClusterName, "leaseID", c.lease)

	if err := c.syncDesiredResources(ctx); err != nil {
		c.setConnection(nil, "")
		return fmt.Errorf("initial desired resource sync failed: %w", err)
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			c.setConnection(nil, "")
			return nil
		case <-ticker.C:
			resp, err := c.client.ReportHeartbeat(ctx, &controlplanev1alpha1.HeartbeatRequest{
				AgentId:    c.cfg.AgentID,
				LeaseId:    c.lease,
				ObservedAt: timestamppb.Now(),
			})
			if err != nil {
				c.setConnection(nil, "")
				return fmt.Errorf("heartbeat failed: %w", err)
			}
			if seconds := resp.GetHeartbeatIntervalSeconds(); seconds > 0 && time.Duration(seconds)*time.Second != interval {
				interval = time.Duration(seconds) * time.Second
				ticker.Reset(interval)
			}
			if err := c.syncDesiredResources(ctx); err != nil {
				c.setConnection(nil, "")
				return fmt.Errorf("desired resource sync failed: %w", err)
			}
		}
	}
}

func (c *Client) PublishResourceEvent(ctx context.Context, event ResourceEvent) error {
	client, lease, ok := c.snapshot()
	if !ok {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := client.PublishResourceEvent(callCtx, &controlplanev1alpha1.ResourceEvent{
		AgentId:     c.cfg.AgentID,
		ClusterName: c.cfg.ClusterName,
		Namespace:   event.Namespace,
		Name:        event.Name,
		Kind:        event.Kind,
		ApiVersion:  event.APIVersion,
		Generation:  event.Generation,
		Phase:       event.Phase,
		Message:     event.Message,
		ObservedAt:  timestamppb.Now(),
		Labels:      event.Labels,
	})
	if err != nil {
		c.log.V(1).Info("publish resource event failed", "agentID", c.cfg.AgentID, "leaseID", lease, "error", err.Error())
	}
	return err
}

func (c *Client) PublishTaskEvent(ctx context.Context, event TaskEvent) error {
	client, lease, ok := c.snapshot()
	if !ok {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := client.PublishTaskEvent(callCtx, &controlplanev1alpha1.TaskEvent{
		AgentId:      c.cfg.AgentID,
		ClusterName:  c.cfg.ClusterName,
		Namespace:    event.Namespace,
		ResourceName: event.ResourceName,
		Generation:   event.Generation,
		TaskName:     event.TaskName,
		TaskPodUid:   event.TaskPodUID,
		Rerun:        event.Rerun,
		Phase:        event.Phase,
		Message:      event.Message,
		ObservedAt:   timestamppb.Now(),
	})
	if err != nil {
		c.log.V(1).Info("publish task event failed", "agentID", c.cfg.AgentID, "leaseID", lease, "error", err.Error())
	}
	return err
}

func (c *Client) PublishApprovalCheckpoint(ctx context.Context, event ApprovalCheckpoint) error {
	client, lease, ok := c.snapshot()
	if !ok {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := client.PublishApprovalCheckpoint(callCtx, &controlplanev1alpha1.ApprovalCheckpoint{
		AgentId:          c.cfg.AgentID,
		ClusterName:      c.cfg.ClusterName,
		Namespace:        event.Namespace,
		ResourceName:     event.ResourceName,
		Generation:       event.Generation,
		TaskPodName:      event.TaskPodName,
		TaskPodUid:       event.TaskPodUID,
		ApprovalRequired: event.ApprovalNeeded,
		Approved:         event.Approved,
		Approver:         event.Approver,
		DecisionReason:   event.DecisionReason,
		ObservedAt:       timestamppb.Now(),
	})
	if err != nil {
		c.log.V(1).Info("publish approval checkpoint failed", "agentID", c.cfg.AgentID, "leaseID", lease, "error", err.Error())
	}
	return err
}

func (c *Client) transportCredentials() (credentials.TransportCredentials, error) {
	if c.cfg.Insecure {
		return insecure.NewCredentials(), nil
	}

	rootCAs, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system cert pool: %w", err)
	}
	if rootCAs == nil {
		rootCAs = x509.NewCertPool()
	}
	if c.cfg.CAFile != "" {
		caPEM, err := os.ReadFile(c.cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read control plane ca file: %w", err)
		}
		if ok := rootCAs.AppendCertsFromPEM(caPEM); !ok {
			return nil, fmt.Errorf("append control plane ca file: no certificates parsed")
		}
	}

	return credentials.NewTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
		ServerName: c.cfg.ServerName,
	}), nil
}

func (c *Client) unaryAuthInterceptor(
	ctx context.Context,
	method string,
	req any,
	reply any,
	cc *grpc.ClientConn,
	invoker grpc.UnaryInvoker,
	opts ...grpc.CallOption,
) error {
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.cfg.SharedSecret)
	return invoker(ctx, method, req, reply, cc, opts...)
}

func (c *Client) snapshot() (controlplanev1alpha1.ManagedControlPlaneClient, string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.cfg.Enabled || c.client == nil || c.lease == "" {
		return nil, "", false
	}
	return c.client, c.lease, true
}

func (c *Client) setConnection(client controlplanev1alpha1.ManagedControlPlaneClient, lease string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.client = client
	c.lease = lease
}
