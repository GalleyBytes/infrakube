package managed

import (
	"fmt"
	"os"
	"runtime/debug"
	"time"
)

const defaultHeartbeatInterval = 30 * time.Second

type Config struct {
	Enabled           bool
	Address           string
	AgentID           string
	ClusterName       string
	Namespace         string
	PodName           string
	SharedSecret      string
	ServerName        string
	CAFile            string
	Insecure          bool
	HeartbeatInterval time.Duration
}

func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}
	if c.Address == "" {
		return fmt.Errorf("managed mode requires a control plane address")
	}
	if c.AgentID == "" {
		return fmt.Errorf("managed mode requires an agent ID")
	}
	if c.ClusterName == "" {
		return fmt.Errorf("managed mode requires a cluster name")
	}
	if c.SharedSecret == "" {
		return fmt.Errorf("managed mode requires a control plane shared secret")
	}
	return nil
}

func (c Config) Normalized() Config {
	out := c
	if out.Namespace == "" {
		out.Namespace = os.Getenv("POD_NAMESPACE")
	}
	if out.PodName == "" {
		out.PodName = os.Getenv("HOSTNAME")
	}
	if out.HeartbeatInterval <= 0 {
		out.HeartbeatInterval = defaultHeartbeatInterval
	}
	return out
}

func BuildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return info.Main.Version
}
