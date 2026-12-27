package config

import "testing"

func validTestConfig() *Config {
	c := &Config{
		VPNPrefix:         "100.64.1.0/24",
		ExternalInterface: "eth0",
		PublicIPs:         []string{"203.0.113.1"},
		PortStart:         1024,
		PortEnd:           65535,
		MinSlotSize:       512,
		AdaptiveTiers:     []Tier{{FreeRatioMin: 0, BlockSize: 512}},
		Redis:             RedisConfig{Addr: "redis:6379", Username: "pba"},
		Nftables:          NftablesConfig{Table: "ip pba_nat", Chain: "pba"},
		VICI:              VICIConfig{ReconnectDelay: 3},
		Metrics:           MetricsConfig{ListenAddr: "0.0.0.0:9101"},
		Controller:        ControllerConfig{ListenAddr: "0.0.0.0:9102"},
		Agent:             AgentConfig{ControllerURL: "http://127.0.0.1:9102", ReconcileIntervalSec: 60},
	}
	return c
}

func TestValidateRejectsUnsafeOrInconsistentConfig(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"noncanonical vpn prefix", func(c *Config) { c.VPNPrefix = "100.64.1.7/24" }},
		{"interface injection", func(c *Config) { c.ExternalInterface = "eth0\nflush ruleset" }},
		{"nft chain injection", func(c *Config) { c.Nftables.Chain = "pba\nflush ruleset" }},
		{"duplicate public ip", func(c *Config) { c.PublicIPs = []string{"203.0.113.1", "203.0.113.1"} }},
		{"port overflow", func(c *Config) { c.PortEnd = 65536 }},
		{"partial slot", func(c *Config) { c.PortEnd = 65534 }},
		{"tier misses zero", func(c *Config) { c.AdaptiveTiers = []Tier{{FreeRatioMin: .5, BlockSize: 512}} }},
		{"tier not slot aligned", func(c *Config) { c.AdaptiveTiers = []Tier{{FreeRatioMin: 0, BlockSize: 513}} }},
		{"controller url userinfo", func(c *Config) { c.Agent.ControllerURL = "http://token@127.0.0.1:9102" }},
		{"controller url path", func(c *Config) { c.Agent.ControllerURL = "http://127.0.0.1:9102/redirect" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validTestConfig()
			tt.mutate(cfg)
			if err := cfg.validate(); err == nil {
				t.Fatal("validate() succeeded, want error")
			}
		})
	}
}

func TestValidateAcceptsProductionShape(t *testing.T) {
	if err := validTestConfig().validate(); err != nil {
		t.Fatalf("validate() = %v", err)
	}
}
