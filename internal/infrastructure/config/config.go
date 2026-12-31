package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 与 config.example.yaml 一一对应。密钥绝不进配置文件。
type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Postgres  PostgresConfig  `yaml:"postgres"`
	Redis     RedisConfig     `yaml:"redis"`
	MasterKey MasterKeyConfig `yaml:"master_key"`
	Admin     AdminConfig     `yaml:"admin"`
	Billing   BillingConfig   `yaml:"billing"`
	Upstream  UpstreamConfig  `yaml:"upstream"`
	Queue     QueueConfig     `yaml:"queue"`
	Logging   LoggingConfig   `yaml:"logging"`

	// 解析后的运行时字段
	PostgresDSN          string         `yaml:"-"`
	RedisAddr            string         `yaml:"-"`
	RedisPassword        string         `yaml:"-"`
	AdminBootstrapPass   string         `yaml:"-"`
	TrustedProxyPrefixes []netip.Prefix `yaml:"-"`
}

type ServerConfig struct {
	Listen          string   `yaml:"listen"`
	WebDir          string   `yaml:"web_dir"`
	TrustedProxies  []string `yaml:"trusted_proxies"`
	SessionTTLHours int      `yaml:"session_ttl_hours"`
	CookieSecure    bool     `yaml:"cookie_secure"`
	MaxBodyBytes    int64    `yaml:"max_body_bytes"`
}

type PostgresConfig struct {
	DSNEnv       string `yaml:"dsn_env"`
	MaxOpenConns int    `yaml:"max_open_conns"`
	MaxIdleConns int    `yaml:"max_idle_conns"`
}

type RedisConfig struct {
	AddrEnv           string `yaml:"addr_env"`
	PasswordEnv       string `yaml:"password_env"`
	DB                int    `yaml:"db"`
	SettledTTLSeconds int    `yaml:"settled_ttl_seconds"`
}

type MasterKeyConfig struct {
	File string `yaml:"file"`
}

type AdminConfig struct {
	BootstrapName        string `yaml:"bootstrap_name"`
	BootstrapPasswordEnv string `yaml:"bootstrap_password_env"`
}

type BillingConfig struct {
	SignupGiftMicro               int64 `yaml:"signup_gift_micro"`
	DefaultMaxTokens              int   `yaml:"default_max_tokens"`
	DisconnectOutputBytesPerToken int64 `yaml:"disconnect_output_bytes_per_token"`
}

type UpstreamConfig struct {
	ConnectTimeoutSeconds    int  `yaml:"connect_timeout_seconds"`
	StreamIdleTimeoutSeconds int  `yaml:"stream_idle_timeout_seconds"`
	AllowInsecureLocal       bool `yaml:"allow_insecure_local"`
	CircuitFailureThreshold  int  `yaml:"circuit_failure_threshold"`
	CircuitCooldownSeconds   int  `yaml:"circuit_cooldown_seconds"`
}

type QueueConfig struct {
	Dir                  string `yaml:"dir"`
	MaxPending           int    `yaml:"max_pending"`
	RetryIntervalSeconds int    `yaml:"retry_interval_seconds"`
}

type LoggingConfig struct {
	Format         string `yaml:"format"`
	File           string `yaml:"file"`
	RotateMaxMB    int    `yaml:"rotate_max_mb"`
	RotateKeepDays int    `yaml:"rotate_keep_days"`
}

func (u UpstreamConfig) ConnectTimeout() time.Duration {
	if u.ConnectTimeoutSeconds <= 0 {
		return 15 * time.Second
	}
	return time.Duration(u.ConnectTimeoutSeconds) * time.Second
}

func (u UpstreamConfig) StreamIdleTimeout() time.Duration {
	if u.StreamIdleTimeoutSeconds <= 0 {
		return 60 * time.Second
	}
	return time.Duration(u.StreamIdleTimeoutSeconds) * time.Second
}

func (u UpstreamConfig) CircuitCooldown() time.Duration {
	if u.CircuitCooldownSeconds <= 0 {
		return 30 * time.Second
	}
	return time.Duration(u.CircuitCooldownSeconds) * time.Second
}

// Load 读取并严格校验 YAML 配置与环境变量。
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaultsAndValidate 填充安全默认值并执行启动校验（C3 拒绝过宽 CIDR 等）。
func (c *Config) ApplyDefaultsAndValidate() error {
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Server.WebDir == "" {
		c.Server.WebDir = "web"
	}
	if len(c.Server.TrustedProxies) == 0 {
		c.Server.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	}
	prefixes, err := ParseAndValidateTrustedProxies(c.Server.TrustedProxies)
	if err != nil {
		return err
	}
	c.TrustedProxyPrefixes = prefixes

	if c.Server.SessionTTLHours <= 0 {
		c.Server.SessionTTLHours = 24
	}
	if c.Server.MaxBodyBytes <= 0 {
		c.Server.MaxBodyBytes = 10 << 20
	}
	if c.Postgres.DSNEnv == "" {
		c.Postgres.DSNEnv = "RELAY_PG_DSN"
	}
	if c.Postgres.MaxOpenConns <= 0 {
		c.Postgres.MaxOpenConns = 25
	}
	if c.Postgres.MaxIdleConns <= 0 {
		c.Postgres.MaxIdleConns = 5
	}
	c.PostgresDSN = strings.TrimSpace(os.Getenv(c.Postgres.DSNEnv))

	if c.Redis.AddrEnv == "" {
		c.Redis.AddrEnv = "RELAY_REDIS_ADDR"
	}
	c.RedisAddr = strings.TrimSpace(os.Getenv(c.Redis.AddrEnv))
	if c.Redis.PasswordEnv != "" {
		c.RedisPassword = os.Getenv(c.Redis.PasswordEnv)
	}
	if c.Redis.SettledTTLSeconds <= 0 {
		c.Redis.SettledTTLSeconds = 86400
	}
	if c.MasterKey.File == "" {
		c.MasterKey.File = "/run/secrets/master.key"
	}
	if c.Admin.BootstrapName == "" {
		c.Admin.BootstrapName = "admin"
	}
	if c.Admin.BootstrapPasswordEnv == "" {
		c.Admin.BootstrapPasswordEnv = "RELAY_ADMIN_PASSWORD"
	}
	c.AdminBootstrapPass = os.Getenv(c.Admin.BootstrapPasswordEnv)

	if c.Billing.SignupGiftMicro < 0 {
		return errors.New("config: billing.signup_gift_micro must be >= 0")
	}
	if c.Billing.DefaultMaxTokens <= 0 {
		c.Billing.DefaultMaxTokens = 4096
	}
	if c.Billing.DisconnectOutputBytesPerToken <= 0 {
		c.Billing.DisconnectOutputBytesPerToken = 2
	}
	if c.Upstream.ConnectTimeoutSeconds <= 0 {
		c.Upstream.ConnectTimeoutSeconds = 15
	}
	if c.Upstream.StreamIdleTimeoutSeconds <= 0 {
		c.Upstream.StreamIdleTimeoutSeconds = 60
	}
	if c.Upstream.CircuitFailureThreshold <= 0 {
		c.Upstream.CircuitFailureThreshold = 5
	}
	if c.Upstream.CircuitCooldownSeconds <= 0 {
		c.Upstream.CircuitCooldownSeconds = 30
	}
	if c.Queue.Dir == "" {
		c.Queue.Dir = "/var/lib/relay-gateway/queue"
	}
	if c.Queue.MaxPending <= 0 {
		c.Queue.MaxPending = 1000
	}
	if c.Queue.RetryIntervalSeconds <= 0 {
		c.Queue.RetryIntervalSeconds = 5
	}
	return nil
}

// ParseAndValidateTrustedProxies C3: 解析并严格拒绝 0.0.0.0/0、::/0 或无效 CIDR。
func ParseAndValidateTrustedProxies(raw []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			// 允许单个 IP 自动补全 /32 或 /128
			addr, aErr := netip.ParseAddr(s)
			if aErr != nil {
				return nil, fmt.Errorf("config: invalid trusted_proxies entry %q: %w", s, err)
			}
			p = netip.PrefixFrom(addr, addr.BitLen())
		}
		if p.Bits() == 0 {
			return nil, fmt.Errorf("config: trusted_proxies entry %q is too wide (0-length prefix forbidden)", s)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
