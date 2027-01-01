package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ForwardConfig configures one local HTTP/1.1 proxy backed by one or more
// in-process SSH tunnel lanes.
type ForwardConfig struct {
	Name                    string `json:"name"`
	LocalPort               int    `json:"localPort"`
	RemotePort              int    `json:"remotePort"`
	PoolSize                int    `json:"poolSize,omitempty"`
	InternalPorts           []int  `json:"internalPorts,omitempty"` // Legacy compatibility: infers PoolSize if PoolSize is omitted.
	ProbePath               string `json:"probePath,omitempty"`
	ProbeExpectedStatuses   []int  `json:"probeExpectedStatuses,omitempty"`
	ResponseHeaderTimeoutMs int    `json:"responseHeaderTimeoutMs,omitempty"`
}

// Config is the JSON configuration loaded by the tunnel supervisor.
type Config struct {
	Host               string          `json:"host"`
	AccessClientID     string          `json:"accessClientId"`
	AccessClientSecret string          `json:"accessClientSecret"`
	SSHUser            string          `json:"sshUser"`
	HostKeyAlias       string          `json:"hostKeyAlias"`
	IdentityFile       string          `json:"identityFile"`
	KnownHostsFile     string          `json:"knownHostsFile,omitempty"`
	RelayPort          int             `json:"relayPort"`
	Forwards           []ForwardConfig `json:"forwards"`
	Edges              []string        `json:"edges,omitempty"`
}

// ServiceSpec is the validated runtime configuration for one proxied service.
type ServiceSpec struct {
	Name                  string
	LocalPort             int
	RemotePort            int
	PoolSize              int
	ProbePath             string
	ProbeExpectedStatuses []int
	ResponseHeaderTimeout time.Duration
}

// LoadConfig reads, parses, and validates a JSON tunnel config file.
func LoadConfig(path string) (Config, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, "", fmt.Errorf("resolve config path: %w", err)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return Config{}, "", fmt.Errorf("read config %s: %w", abs, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, "", fmt.Errorf("parse config %s: %w", abs, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, "", err
	}
	return cfg, filepath.Dir(abs), nil
}

// Validate checks required fields and port uniqueness.
func (c *Config) Validate() error {
	required := []struct {
		name  string
		value string
	}{
		{"host", c.Host},
		{"accessClientId", c.AccessClientID},
		{"accessClientSecret", c.AccessClientSecret},
		{"sshUser", c.SSHUser},
		{"hostKeyAlias", c.HostKeyAlias},
		{"identityFile", c.IdentityFile},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("config.%s must be a non-empty string", field.name)
		}
	}
	if c.RelayPort < 1 || c.RelayPort > 65535 {
		return fmt.Errorf("invalid relayPort: %d", c.RelayPort)
	}
	if len(c.Forwards) == 0 {
		return errors.New("config.forwards must be a non-empty array")
	}
	_, err := c.ServiceSpecs()
	return err
}

// ServiceSpecs resolves defaults and validates all forward entries.
func (c *Config) ServiceSpecs() ([]ServiceSpec, error) {
	usedPorts := map[int]bool{c.RelayPort: true}
	specs := make([]ServiceSpec, 0, len(c.Forwards))
	for _, fwd := range c.Forwards {
		if strings.TrimSpace(fwd.Name) == "" {
			return nil, errors.New("forward name must be non-empty")
		}
		if fwd.LocalPort < 1 || fwd.LocalPort > 65535 {
			return nil, fmt.Errorf("invalid %s.localPort: %d", fwd.Name, fwd.LocalPort)
		}
		if fwd.RemotePort < 1 || fwd.RemotePort > 65535 {
			return nil, fmt.Errorf("invalid %s.remotePort: %d", fwd.Name, fwd.RemotePort)
		}
		if usedPorts[fwd.LocalPort] {
			return nil, fmt.Errorf("duplicate local port %d", fwd.LocalPort)
		}
		usedPorts[fwd.LocalPort] = true

		poolSize := fwd.PoolSize
		if poolSize <= 0 && len(fwd.InternalPorts) > 0 {
			poolSize = len(fwd.InternalPorts)
		}
		if poolSize <= 0 {
			poolSize = 1
		}
		if poolSize > 16 {
			return nil, fmt.Errorf("%s.poolSize %d exceeds maximum 16", fwd.Name, poolSize)
		}

		probePath := fwd.ProbePath
		if probePath == "" {
			probePath = "/"
		}
		if !strings.HasPrefix(probePath, "/") {
			probePath = "/" + probePath
		}

		var expected []int
		if len(fwd.ProbeExpectedStatuses) > 0 {
			expected = append([]int(nil), fwd.ProbeExpectedStatuses...)
		}

		var headerTimeout time.Duration
		if fwd.ResponseHeaderTimeoutMs > 0 {
			headerTimeout = time.Duration(fwd.ResponseHeaderTimeoutMs) * time.Millisecond
		}

		specs = append(specs, ServiceSpec{
			Name:                  fwd.Name,
			LocalPort:             fwd.LocalPort,
			RemotePort:            fwd.RemotePort,
			PoolSize:              poolSize,
			ProbePath:             probePath,
			ProbeExpectedStatuses: expected,
			ResponseHeaderTimeout: headerTimeout,
		})
	}
	return specs, nil
}

// ResolvedKnownHostsPath returns the configured known_hosts path or ~/.ssh/known_hosts.
func (c *Config) ResolvedKnownHostsPath() (string, error) {
	if strings.TrimSpace(c.KnownHostsFile) != "" {
		return filepath.Abs(c.KnownHostsFile)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir for known_hosts: %w", err)
	}
	return filepath.Join(home, ".ssh", "known_hosts"), nil
}
