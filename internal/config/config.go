package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	VPNPrefix         string           `yaml:"vpn_prefix"`
	ExternalInterface string           `yaml:"external_interface"`
	PublicIPs         []string         `yaml:"public_ips"`
	PortStart         int              `yaml:"port_start"`
	PortEnd           int              `yaml:"port_end"`
	MinSlotSize       int              `yaml:"min_slot_size"`
	AdaptiveTiers     []Tier           `yaml:"adaptive_tiers"`
	Redis             RedisConfig      `yaml:"redis"`
	Postgres          PostgresConfig   `yaml:"postgres"`
	Nftables          NftablesConfig   `yaml:"nftables"`
	VICI              VICIConfig       `yaml:"vici"`
	Metrics           MetricsConfig    `yaml:"metrics"`
	Controller        ControllerConfig `yaml:"controller"`
	Agent             AgentConfig      `yaml:"agent"`
}

type Tier struct {
	FreeRatioMin float64 `yaml:"free_ratio_min"`
	BlockSize    int     `yaml:"block_size"`
}

type RedisConfig struct {
	Addr     string `yaml:"addr"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	DB       int    `yaml:"db"`
}

type PostgresConfig struct {
	DSN string `yaml:"dsn"`
}

type NftablesConfig struct {
	Table string `yaml:"table"`
	Chain string `yaml:"chain"`
}

type VICIConfig struct {
	SocketPath     string `yaml:"socket_path"`
	ReconnectDelay int    `yaml:"reconnect_delay_sec"`
}

type MetricsConfig struct {
	ListenAddr string `yaml:"listen_addr"`
}

// ControllerConfig configures the pba-controller HTTP API server.
type ControllerConfig struct {
	ListenAddr string `yaml:"listen_addr"`
}

// AgentConfig configures the pba-agent's connection to the controller API
// and its periodic reconcile cadence.
type AgentConfig struct {
	ControllerURL        string `yaml:"controller_url"`
	ReconcileIntervalSec int    `yaml:"reconcile_interval_sec"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.resolveSecrets(); err != nil {
		return nil, fmt.Errorf("resolve secrets: %w", err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.MinSlotSize == 0 {
		c.MinSlotSize = 512
	}
	if c.PortStart == 0 {
		c.PortStart = 1024
	}
	if c.PortEnd == 0 {
		c.PortEnd = 65535
	}
	if c.Nftables.Table == "" {
		// Dedicated PBA table: never share "ip nat" with Docker's
		// iptables-nft backed rules. See docs/containerization-migration.md §4.
		c.Nftables.Table = "ip pba_nat"
	}
	if c.Nftables.Chain == "" {
		c.Nftables.Chain = "pba"
	}
	if c.VICI.SocketPath == "" {
		c.VICI.SocketPath = "/var/run/charon.vici"
	}
	if c.VICI.ReconnectDelay == 0 {
		c.VICI.ReconnectDelay = 3
	}
	if c.Metrics.ListenAddr == "" {
		c.Metrics.ListenAddr = "0.0.0.0:9101"
	}
	if c.Redis.Addr == "" {
		c.Redis.Addr = "127.0.0.1:6379"
	}
	if c.Redis.Username == "" {
		c.Redis.Username = "pba"
	}
	if c.Controller.ListenAddr == "" {
		c.Controller.ListenAddr = "0.0.0.0:9102"
	}
	if c.Agent.ControllerURL == "" {
		c.Agent.ControllerURL = "http://127.0.0.1:9102"
	}
	if c.Agent.ReconcileIntervalSec == 0 {
		c.Agent.ReconcileIntervalSec = 60
	}
	if len(c.AdaptiveTiers) == 0 {
		c.AdaptiveTiers = []Tier{
			{FreeRatioMin: 0.75, BlockSize: 4096},
			{FreeRatioMin: 0.50, BlockSize: 2048},
			{FreeRatioMin: 0.25, BlockSize: 1024},
			{FreeRatioMin: 0.00, BlockSize: 512},
		}
	}
}

// resolveSecrets fills in Postgres DSN and Redis password from the
// environment (or a file referenced by the environment) when the config
// file left them blank. This lets secrets be injected at runtime (env var or
// Docker secret file) without ever being written to the config file or a
// container image. os.ExpandEnv is deliberately not used: it silently turns
// unset variables into empty strings, which would make a missing secret
// indistinguishable from an intentionally empty one.
func (c *Config) resolveSecrets() error {
	dsn, err := ResolveSecret(c.Postgres.DSN, "PBA_PG_DSN", "PBA_PG_DSN_FILE")
	if err != nil {
		return fmt.Errorf("postgres dsn: %w", err)
	}
	c.Postgres.DSN = dsn

	pw, err := ResolveSecret(c.Redis.Password, "PBA_REDIS_PASSWORD", "PBA_REDIS_PASSWORD_FILE")
	if err != nil {
		return fmt.Errorf("redis password: %w", err)
	}
	c.Redis.Password = pw

	return nil
}

// ResolveSecret returns direct if non-empty. Otherwise it checks envVar,
// then reads the file referenced by envFileVar (trimming surrounding
// whitespace). If none are set, it returns an empty string with no error;
// callers that require a non-empty value must check for that themselves.
//
// This is exported so callers outside this package (e.g. the API bearer
// token, which is not part of Config) can use the same *_FILE convention.
func ResolveSecret(direct, envVar, envFileVar string) (string, error) {
	if direct != "" {
		return direct, nil
	}
	if v := os.Getenv(envVar); v != "" {
		return v, nil
	}
	if path := os.Getenv(envFileVar); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s (%s): %w", envFileVar, path, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return "", nil
}

func (c *Config) validate() error {
	ip, network, err := net.ParseCIDR(c.VPNPrefix)
	if err != nil || ip.To4() == nil || !ip.Equal(network.IP) {
		return fmt.Errorf("vpn_prefix %q must be a canonical IPv4 CIDR", c.VPNPrefix)
	}
	if !validInterfaceName(c.ExternalInterface) {
		return fmt.Errorf("external_interface %q is invalid", c.ExternalInterface)
	}
	tableParts := strings.Fields(c.Nftables.Table)
	if len(tableParts) != 2 || tableParts[0] != "ip" || !validNftIdentifier(tableParts[1]) || !validNftIdentifier(c.Nftables.Chain) {
		return fmt.Errorf("nftables table/chain is invalid")
	}
	if len(c.PublicIPs) == 0 {
		return fmt.Errorf("public_ips must not be empty")
	}
	if c.PortStart < 1 || c.PortEnd > 65535 || c.PortStart >= c.PortEnd {
		return fmt.Errorf("port range %d-%d must be within 1-65535 and non-empty", c.PortStart, c.PortEnd)
	}
	if c.MinSlotSize <= 0 || (c.MinSlotSize&(c.MinSlotSize-1)) != 0 {
		return fmt.Errorf("min_slot_size must be a positive power of 2, got %d", c.MinSlotSize)
	}
	portCount := c.PortEnd - c.PortStart + 1
	if portCount < c.MinSlotSize || portCount%c.MinSlotSize != 0 {
		return fmt.Errorf("port range size %d must be a positive multiple of min_slot_size %d", portCount, c.MinSlotSize)
	}
	seenPublicIPs := make(map[string]bool, len(c.PublicIPs))
	for _, publicIP := range c.PublicIPs {
		ip := net.ParseIP(publicIP)
		if ip == nil || ip.To4() == nil || ip.String() != publicIP || !ip.IsGlobalUnicast() {
			return fmt.Errorf("public_ip %q must be a canonical unicast IPv4 address", publicIP)
		}
		canonical := ip.String()
		if seenPublicIPs[canonical] {
			return fmt.Errorf("public_ip %q is duplicated", publicIP)
		}
		seenPublicIPs[canonical] = true
	}
	coversZero := false
	for i, tier := range c.AdaptiveTiers {
		if math.IsNaN(tier.FreeRatioMin) || math.IsInf(tier.FreeRatioMin, 0) || tier.FreeRatioMin < 0 || tier.FreeRatioMin > 1 {
			return fmt.Errorf("adaptive_tiers[%d].free_ratio_min must be between 0 and 1", i)
		}
		if tier.BlockSize < c.MinSlotSize || tier.BlockSize > portCount || tier.BlockSize%c.MinSlotSize != 0 {
			return fmt.Errorf("adaptive_tiers[%d].block_size must be a multiple of min_slot_size within the port range", i)
		}
		coversZero = coversZero || tier.FreeRatioMin == 0
	}
	if !coversZero {
		return fmt.Errorf("adaptive_tiers must include a free_ratio_min of 0")
	}
	if _, _, err := net.SplitHostPort(c.Redis.Addr); err != nil {
		return fmt.Errorf("redis.addr %q must be host:port: %w", c.Redis.Addr, err)
	}
	if c.Redis.DB < 0 {
		return fmt.Errorf("redis.db must be >= 0")
	}
	if c.Redis.Username == "" || strings.IndexFunc(c.Redis.Username, func(r rune) bool { return r <= 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("redis.username is invalid")
	}
	if _, _, err := net.SplitHostPort(c.Metrics.ListenAddr); err != nil {
		return fmt.Errorf("metrics.listen_addr %q must be host:port: %w", c.Metrics.ListenAddr, err)
	}
	if _, _, err := net.SplitHostPort(c.Controller.ListenAddr); err != nil {
		return fmt.Errorf("controller.listen_addr %q must be host:port: %w", c.Controller.ListenAddr, err)
	}
	controllerURL, err := url.Parse(c.Agent.ControllerURL)
	if err != nil || (controllerURL.Scheme != "http" && controllerURL.Scheme != "https") || controllerURL.Host == "" ||
		controllerURL.User != nil || (controllerURL.Path != "" && controllerURL.Path != "/") || controllerURL.RawQuery != "" || controllerURL.Fragment != "" {
		return fmt.Errorf("agent.controller_url %q must be an http(s) URL without userinfo", c.Agent.ControllerURL)
	}
	if c.Agent.ReconcileIntervalSec <= 0 || c.VICI.ReconnectDelay <= 0 {
		return fmt.Errorf("reconcile and reconnect intervals must be positive")
	}
	return nil
}

func validNftIdentifier(value string) bool {
	if value == "" {
		return false
	}
	for i, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || (i > 0 && r >= '0' && r <= '9') || (i > 0 && (r == '.' || r == '-')) {
			continue
		}
		return false
	}
	return true
}

func validInterfaceName(name string) bool {
	if name == "" || len(name) > 15 {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("_.:-", r) {
			continue
		}
		return false
	}
	return true
}
