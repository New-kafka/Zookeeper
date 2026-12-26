// Package config loads and validates the Zookeeper configuration.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/viper"
)

// Environment variables that override the file-based secrets.
const (
	EnvAPIKey       = "ZK_API_KEY"
	EnvBrokerAPIKey = "ZK_BROKER_API_KEY"
)

// BrokerConfig is one entry of the brokers list. Host is the broker base URL, e.g. http://broker1:8080.
type BrokerConfig struct {
	Name string `mapstructure:"name"`
	Host string `mapstructure:"host"`
}

// PostgresConfig is the coordinator database.
type PostgresConfig struct {
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	User     string `mapstructure:"user"`
	Password string `mapstructure:"password"`
	DBName   string `mapstructure:"dbname"`
	SSLMode  string `mapstructure:"sslmode"`
}

// Config is the full Zookeeper configuration. Keys match the YAML names through mapstructure tags.
type Config struct {
	Port                      int            `mapstructure:"port"`
	LogLevel                  string         `mapstructure:"log_level"`
	HealthCheckPath           string         `mapstructure:"health_check_path"`
	Replica                   int            `mapstructure:"replica"`
	BrokerHealthCheckInterval time.Duration  `mapstructure:"broker_health_check_interval"`
	BrokerRequestTimeout      time.Duration  `mapstructure:"broker_request_timeout"`
	BrokerFailureThreshold    int            `mapstructure:"broker_failure_threshold"`
	AutoScalingInterval       time.Duration  `mapstructure:"auto_scaling_interval"`
	ScaleFactor               int            `mapstructure:"scale_factor"`
	AllowRejoinCleanup        bool           `mapstructure:"allow_rejoin_cleanup"`
	APIKey                    string         `mapstructure:"api_key"`
	BrokerAPIKey              string         `mapstructure:"broker_api_key"`
	Brokers                   []BrokerConfig `mapstructure:"brokers"`
	Postgres                  PostgresConfig `mapstructure:"postgres"`
}

// setDefaults registers the default for every optional key.
func setDefaults(v *viper.Viper) {
	v.SetDefault("port", 8000)
	v.SetDefault("log_level", "info")
	v.SetDefault("health_check_path", "/healthz")
	v.SetDefault("replica", 1)
	v.SetDefault("broker_health_check_interval", 10*time.Second)
	v.SetDefault("broker_request_timeout", 5*time.Second)
	v.SetDefault("broker_failure_threshold", 3)
	v.SetDefault("auto_scaling_interval", 15*time.Second)
	v.SetDefault("scale_factor", 2)
	v.SetDefault("allow_rejoin_cleanup", false)
	v.SetDefault("api_key", "")
	v.SetDefault("broker_api_key", "")
	v.SetDefault("postgres.sslmode", "disable")
}

// Load applies defaults, binds the secret environment overrides, unmarshals and validates the config.
// Any error is returned; callers should treat it as fatal.
func Load(v *viper.Viper) (*Config, error) {
	setDefaults(v)
	if err := v.BindEnv("api_key", EnvAPIKey); err != nil {
		return nil, fmt.Errorf("bind %s: %w", EnvAPIKey, err)
	}
	if err := v.BindEnv("broker_api_key", EnvBrokerAPIKey); err != nil {
		return nil, fmt.Errorf("bind %s: %w", EnvBrokerAPIKey, err)
	}
	// Same env override as Broker so deployments can keep the DB password out of YAML.
	if err := v.BindEnv("postgres.password", "POSTGRES_PASSWORD"); err != nil {
		return nil, fmt.Errorf("bind POSTGRES_PASSWORD: %w", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks every field and reports all problems at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...interface{}) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if c.Port < 1 || c.Port > 65535 {
		add("port must be between 1 and 65535, got %d", c.Port)
	}
	if c.HealthCheckPath == "" || c.HealthCheckPath[0] != '/' {
		add("health_check_path must start with '/', got %q", c.HealthCheckPath)
	}
	if c.Replica < 1 {
		add("replica must be >= 1, got %d", c.Replica)
	}
	if c.BrokerHealthCheckInterval <= 0 {
		add("broker_health_check_interval must be > 0, got %s", c.BrokerHealthCheckInterval)
	}
	if c.AutoScalingInterval <= 0 {
		add("auto_scaling_interval must be > 0, got %s", c.AutoScalingInterval)
	}
	if c.BrokerRequestTimeout <= 0 {
		add("broker_request_timeout must be > 0, got %s", c.BrokerRequestTimeout)
	}
	if c.BrokerFailureThreshold < 1 {
		add("broker_failure_threshold must be >= 1, got %d", c.BrokerFailureThreshold)
	}
	if c.ScaleFactor < 1 {
		add("scale_factor must be >= 1, got %d", c.ScaleFactor)
	}

	if len(c.Brokers) == 0 {
		add("at least one broker must be configured under brokers")
	}
	seen := make(map[string]bool, len(c.Brokers))
	for i, b := range c.Brokers {
		if b.Name == "" {
			add("brokers[%d]: name is required", i)
		} else if seen[b.Name] {
			add("brokers[%d]: duplicate name %q", i, b.Name)
		}
		seen[b.Name] = true
		if err := validateHost(b.Host); err != nil {
			add("brokers[%d] (%s): %v", i, b.Name, err)
		}
	}
	if c.Replica > len(c.Brokers) {
		add("replica (%d) cannot exceed the number of brokers (%d)", c.Replica, len(c.Brokers))
	}

	if c.Postgres.Host == "" {
		add("postgres.host is required")
	}
	if c.Postgres.Port < 1 || c.Postgres.Port > 65535 {
		add("postgres.port must be between 1 and 65535, got %d", c.Postgres.Port)
	}
	if c.Postgres.User == "" {
		add("postgres.user is required")
	}
	if c.Postgres.DBName == "" {
		add("postgres.dbname is required")
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration: %w", errors.Join(errs...))
	}
	return nil
}

// validateHost requires an absolute http or https URL.
func validateHost(host string) error {
	if host == "" {
		return errors.New("host is required")
	}
	u, err := url.Parse(host)
	if err != nil {
		return fmt.Errorf("host is not a valid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("host must start with http:// or https://, got %q", host)
	}
	if u.Host == "" {
		return fmt.Errorf("host %q has no hostname", host)
	}
	return nil
}
