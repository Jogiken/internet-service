package config

import (
	"fmt"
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
	if len(c.PublicIPs) == 0 {
		return fmt.Errorf("public_ips must not be empty")
	}
	if c.Postgres.DSN == "" {
		return fmt.Errorf("postgres.dsn must not be empty (set it directly, or via PBA_PG_DSN / PBA_PG_DSN_FILE)")
	}
	if c.PortStart >= c.PortEnd {
		return fmt.Errorf("port_start (%d) must be less than port_end (%d)", c.PortStart, c.PortEnd)
	}
	if c.MinSlotSize <= 0 || (c.MinSlotSize&(c.MinSlotSize-1)) != 0 {
		return fmt.Errorf("min_slot_size must be a positive power of 2, got %d", c.MinSlotSize)
	}
	return nil
}
