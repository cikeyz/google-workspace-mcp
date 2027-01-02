package tunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxHeaderTimeoutMs = int((24 * time.Hour) / time.Millisecond)

// ForwardConfig configures one local HTTP/1.1 proxy backed by one or more
// in-process SSH tunnel lanes.
type ForwardConfig struct {
	Name                    string            `json:"name"`
	LocalPort               int               `json:"localPort"`
	RemotePort              int               `json:"remotePort"`
	PoolSize                int               `json:"poolSize,omitempty"`
	InternalPorts           []int             `json:"internalPorts,omitempty"` // Legacy compatibility: infers PoolSize if PoolSize is omitted.
	ProbePath               string            `json:"probePath,omitempty"`
	ProbeExpectedStatuses   []int             `json:"probeExpectedStatuses,omitempty"`
	ResponseHeaderTimeoutMs int               `json:"responseHeaderTimeoutMs,omitempty"`
	FileBridge              *FileBridgeConfig `json:"fileBridge,omitempty"`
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

	// ConfigPath is populated by LoadConfig and excluded from JSON serialization
	// so the file bridge can block reading the tunnel config file itself.
	ConfigPath string `json:"-"`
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
	FileBridge            *FileBridgeConfig
}

// LoadConfig reads, parses, normalizes paths relative to the config directory,
// and validates a JSON tunnel config file.
func LoadConfig(path string) (Config, string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, "", fmt.Errorf("resolve config path: %w", err)
	}
	cfgDir := filepath.Dir(abs)
	raw, err := os.ReadFile(abs)
	if err != nil {
		return Config{}, cfgDir, fmt.Errorf("read config %s: %w", abs, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, cfgDir, fmt.Errorf("parse config %s: %w", abs, err)
	}
	cfg.ConfigPath = abs
	if err := cfg.normalizePaths(cfgDir); err != nil {
		return Config{}, cfgDir, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, cfgDir, err
	}
	return cfg, cfgDir, nil
}

func (c *Config) normalizePaths(baseDir string) error {
	if strings.TrimSpace(c.IdentityFile) != "" {
		resolved, err := resolveConfigPath(c.IdentityFile, baseDir)
		if err != nil {
			return fmt.Errorf("resolve identityFile: %w", err)
		}
		c.IdentityFile = resolved
	}
	if strings.TrimSpace(c.KnownHostsFile) != "" {
		resolved, err := resolveConfigPath(c.KnownHostsFile, baseDir)
		if err != nil {
			return fmt.Errorf("resolve knownHostsFile: %w", err)
		}
		c.KnownHostsFile = resolved
	}
	for i := range c.Forwards {
		fb := c.Forwards[i].FileBridge
		if fb == nil {
			continue
		}
		if strings.TrimSpace(fb.DownloadDir) != "" {
			resolved, err := resolveConfigPath(fb.DownloadDir, baseDir)
			if err != nil {
				return fmt.Errorf("resolve %s.fileBridge.downloadDir: %w", c.Forwards[i].Name, err)
			}
			fb.DownloadDir = resolved
		}
		for j := range fb.UploadRoots {
			if strings.TrimSpace(fb.UploadRoots[j]) == "" {
				continue
			}
			resolved, err := resolveConfigPath(fb.UploadRoots[j], baseDir)
			if err != nil {
				return fmt.Errorf("resolve %s.fileBridge.uploadRoots[%d]: %w", c.Forwards[i].Name, j, err)
			}
			fb.UploadRoots[j] = resolved
		}
	}
	return nil
}

func resolveConfigPath(raw string, baseDir string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand ~: %w", err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	if baseDir != "" {
		return filepath.Clean(filepath.Join(baseDir, p)), nil
	}
	return filepath.Abs(p)
}

// Validate checks required fields, host-key alias syntax, and port/name uniqueness.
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
	if _, err := NormalizeHostKeyAddr(c.HostKeyAlias); err != nil {
		return fmt.Errorf("invalid config.hostKeyAlias: %w", err)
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

// NormalizeHostKeyAddr converts a HostKeyAlias into a host:port address suitable
// for golang.org/x/crypto/ssh/knownhosts without double-wrapping brackets or ports.
func NormalizeHostKeyAddr(alias string) (string, error) {
	a := strings.TrimSpace(alias)
	if a == "" {
		return "", errors.New("empty hostKeyAlias")
	}
	// Bracketed IPv6 without port: "[2001:db8::1]"
	if strings.HasPrefix(a, "[") && strings.HasSuffix(a, "]") {
		inner := a[1 : len(a)-1]
		if ip := net.ParseIP(inner); ip != nil {
			return net.JoinHostPort(inner, "22"), nil
		}
		return "", fmt.Errorf("invalid bracketed host %q", alias)
	}
	// Bare IPv6 literal without port: "2001:db8::1"
	if ip := net.ParseIP(a); ip != nil {
		return net.JoinHostPort(a, "22"), nil
	}
	// Already host:port or [host]:port
	if host, portStr, err := net.SplitHostPort(a); err == nil {
		if strings.TrimSpace(host) == "" {
			return "", fmt.Errorf("empty host in %q", alias)
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return "", fmt.Errorf("invalid port %q in %q", portStr, alias)
		}
		return net.JoinHostPort(host, strconv.Itoa(port)), nil
	}
	if strings.ContainsAny(a, "[]") {
		return "", fmt.Errorf("malformed brackets in %q", alias)
	}
	return net.JoinHostPort(a, "22"), nil
}

// ServiceSpecs resolves defaults and validates all forward entries.
func (c *Config) ServiceSpecs() ([]ServiceSpec, error) {
	usedPorts := map[int]bool{c.RelayPort: true}
	usedNames := map[string]bool{}
	specs := make([]ServiceSpec, 0, len(c.Forwards))
	for _, fwd := range c.Forwards {
		name := strings.TrimSpace(fwd.Name)
		if name == "" {
			return nil, errors.New("forward name must be non-empty")
		}
		lowerName := strings.ToLower(name)
		if usedNames[lowerName] {
			return nil, fmt.Errorf("duplicate forward name %q", name)
		}
		usedNames[lowerName] = true

		if fwd.LocalPort < 1 || fwd.LocalPort > 65535 {
			return nil, fmt.Errorf("invalid %s.localPort: %d", name, fwd.LocalPort)
		}
		if fwd.RemotePort < 1 || fwd.RemotePort > 65535 {
			return nil, fmt.Errorf("invalid %s.remotePort: %d", name, fwd.RemotePort)
		}
		if usedPorts[fwd.LocalPort] {
			return nil, fmt.Errorf("duplicate local port %d", fwd.LocalPort)
		}
		usedPorts[fwd.LocalPort] = true

		for _, port := range fwd.InternalPorts {
			if port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid %s.internalPorts entry: %d", name, port)
			}
		}

		if fwd.PoolSize < 0 {
			return nil, fmt.Errorf("invalid %s.poolSize: %d", name, fwd.PoolSize)
		}
		poolSize := fwd.PoolSize
		if poolSize == 0 && len(fwd.InternalPorts) > 0 {
			poolSize = len(fwd.InternalPorts)
		}
		if poolSize == 0 {
			poolSize = 1
		}
		if poolSize > 16 {
			return nil, fmt.Errorf("%s.poolSize %d exceeds maximum 16", name, poolSize)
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
			expected = make([]int, 0, len(fwd.ProbeExpectedStatuses))
			for _, st := range fwd.ProbeExpectedStatuses {
				if st < 100 || st > 599 {
					return nil, fmt.Errorf("invalid %s.probeExpectedStatuses value: %d (must be 100-599)", name, st)
				}
				expected = append(expected, st)
			}
		}

		if fwd.ResponseHeaderTimeoutMs < 0 || fwd.ResponseHeaderTimeoutMs > maxHeaderTimeoutMs {
			return nil, fmt.Errorf("invalid %s.responseHeaderTimeoutMs: %d", name, fwd.ResponseHeaderTimeoutMs)
		}
		var headerTimeout time.Duration
		if fwd.ResponseHeaderTimeoutMs > 0 {
			headerTimeout = time.Duration(fwd.ResponseHeaderTimeoutMs) * time.Millisecond
		}

		var fbCopy *FileBridgeConfig
		if fwd.FileBridge != nil {
			if fwd.FileBridge.Enabled {
				if strings.TrimSpace(fwd.FileBridge.DownloadDir) == "" {
					return nil, fmt.Errorf("%s.fileBridge.downloadDir is required when fileBridge is enabled", name)
				}
				if fwd.FileBridge.MaxDownloadMiB < 0 || fwd.FileBridge.MaxDownloadMiB > maxBridgeMaxDownloadMiB {
					return nil, fmt.Errorf("invalid %s.fileBridge.maxDownloadMiB: %d", name, fwd.FileBridge.MaxDownloadMiB)
				}
				if fwd.FileBridge.MaxUploadMiB < 0 || fwd.FileBridge.MaxUploadMiB > maxBridgeMaxUploadMiB {
					return nil, fmt.Errorf("invalid %s.fileBridge.maxUploadMiB: %d", name, fwd.FileBridge.MaxUploadMiB)
				}
				for idx, root := range fwd.FileBridge.UploadRoots {
					if strings.TrimSpace(root) == "" {
						return nil, fmt.Errorf("%s.fileBridge.uploadRoots[%d] must be non-empty", name, idx)
					}
				}
			}
			cloned := *fwd.FileBridge
			if len(fwd.FileBridge.UploadRoots) > 0 {
				cloned.UploadRoots = append([]string(nil), fwd.FileBridge.UploadRoots...)
			}
			fbCopy = &cloned
		}

		specs = append(specs, ServiceSpec{
			Name:                  name,
			LocalPort:             fwd.LocalPort,
			RemotePort:            fwd.RemotePort,
			PoolSize:              poolSize,
			ProbePath:             probePath,
			ProbeExpectedStatuses: expected,
			ResponseHeaderTimeout: headerTimeout,
			FileBridge:            fbCopy,
		})
	}
	return specs, nil
}

// ResolvedKnownHostsPath returns the configured known_hosts path or ~/.ssh/known_hosts.
func (c *Config) ResolvedKnownHostsPath() (string, error) {
	if strings.TrimSpace(c.KnownHostsFile) != "" {
		return resolveConfigPath(c.KnownHostsFile, "")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir for known_hosts: %w", err)
	}
	return filepath.Join(home, ".ssh", "known_hosts"), nil
}
