package config

import (
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
)

func validConfig() *Config {
	return &Config{
		Port:                      8000,
		HealthCheckPath:           "/healthz",
		Replica:                   1,
		BrokerHealthCheckInterval: 10 * time.Second,
		BrokerRequestTimeout:      5 * time.Second,
		BrokerFailureThreshold:    3,
		AutoScalingInterval:       15 * time.Second,
		ScaleFactor:               2,
		Brokers:                   []BrokerConfig{{Name: "b1", Host: "http://broker:8080"}},
		Postgres:                  PostgresConfig{Host: "pg", Port: 5432, User: "postgres", DBName: "postgres"},
	}
}

func TestSetDefaults(t *testing.T) {
	v := viper.New()
	setDefaults(v)

	if got := v.GetDuration("broker_health_check_interval"); got != 10*time.Second {
		t.Errorf("broker_health_check_interval = %s, want 10s", got)
	}
	if got := v.GetDuration("auto_scaling_interval"); got != 15*time.Second {
		t.Errorf("auto_scaling_interval = %s, want 15s", got)
	}
	if got := v.GetInt("scale_factor"); got != 2 {
		t.Errorf("scale_factor = %d, want 2", got)
	}
	if got := v.GetInt("replica"); got != 1 {
		t.Errorf("replica = %d, want 1", got)
	}
	if got := v.GetString("health_check_path"); got != "/healthz" {
		t.Errorf("health_check_path = %q, want /healthz", got)
	}
	if got := v.GetInt("port"); got != 8000 {
		t.Errorf("port = %d, want 8000", got)
	}
	if got := v.GetDuration("broker_request_timeout"); got != 5*time.Second {
		t.Errorf("broker_request_timeout = %s, want 5s", got)
	}
	if got := v.GetInt("broker_failure_threshold"); got != 3 {
		t.Errorf("broker_failure_threshold = %d, want 3", got)
	}
	if v.GetBool("allow_rejoin_cleanup") {
		t.Errorf("allow_rejoin_cleanup defaults to true, want false")
	}
}

func TestValidConfigPasses(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestValidateRejectsBadConfig(t *testing.T) {
	cases := map[string]func(c *Config){
		"replica zero":           func(c *Config) { c.Replica = 0 },
		"replica above brokers":  func(c *Config) { c.Replica = 2 },
		"zero health interval":   func(c *Config) { c.BrokerHealthCheckInterval = 0 },
		"zero scaling interval":  func(c *Config) { c.AutoScalingInterval = 0 },
		"zero request timeout":   func(c *Config) { c.BrokerRequestTimeout = 0 },
		"scale factor zero":      func(c *Config) { c.ScaleFactor = 0 },
		"failure threshold zero": func(c *Config) { c.BrokerFailureThreshold = 0 },
		"no brokers":             func(c *Config) { c.Brokers = nil },
		"broker without name":    func(c *Config) { c.Brokers[0].Name = "" },
		"broker without scheme":  func(c *Config) { c.Brokers[0].Host = "broker:8080" },
		"broker without host":    func(c *Config) { c.Brokers[0].Host = "" },
		"duplicate broker name": func(c *Config) {
			c.Brokers = append(c.Brokers, BrokerConfig{Name: "b1", Host: "http://other:8080"})
		},
		"postgres host missing": func(c *Config) { c.Postgres.Host = "" },
		"postgres port zero":    func(c *Config) { c.Postgres.Port = 0 },
		"postgres user missing": func(c *Config) { c.Postgres.User = "" },
		"postgres db missing":   func(c *Config) { c.Postgres.DBName = "" },
		"port out of range":     func(c *Config) { c.Port = 70000 },
		"health path relative":  func(c *Config) { c.HealthCheckPath = "healthz" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			mutate(c)
			if err := c.Validate(); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
}

func TestLoadFromYAMLWithEnvOverrides(t *testing.T) {
	t.Setenv(EnvAPIKey, "front-secret")
	t.Setenv(EnvBrokerAPIKey, "broker-secret")

	const doc = `
replica: 1
brokers:
  - name: "node1"
    host: "http://broker:8080"
postgres:
  host: "postgres-zookeeper"
  port: 5432
  dbname: "postgres"
  user: "postgres"
  password: "postgres"
broker_health_check_interval: 7s
`
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader(doc)); err != nil {
		t.Fatalf("read yaml: %v", err)
	}
	cfg, err := Load(v)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.APIKey != "front-secret" {
		t.Errorf("APIKey = %q, want env value", cfg.APIKey)
	}
	if cfg.BrokerAPIKey != "broker-secret" {
		t.Errorf("BrokerAPIKey = %q, want env value", cfg.BrokerAPIKey)
	}
	if cfg.Brokers[0].Host != "http://broker:8080" {
		t.Errorf("broker host = %q; the key must be read as host", cfg.Brokers[0].Host)
	}
	if cfg.BrokerHealthCheckInterval != 7*time.Second {
		t.Errorf("interval = %s, want 7s", cfg.BrokerHealthCheckInterval)
	}
	if cfg.AutoScalingInterval != 15*time.Second {
		t.Errorf("unset interval = %s, want default 15s", cfg.AutoScalingInterval)
	}
	if cfg.Postgres.SSLMode != "disable" {
		t.Errorf("sslmode = %q, want default disable", cfg.Postgres.SSLMode)
	}
}

func TestLoadFailsOnInvalidConfig(t *testing.T) {
	v := viper.New()
	v.SetConfigType("yaml")
	if err := v.ReadConfig(strings.NewReader("replica: 1\n")); err != nil {
		t.Fatalf("read yaml: %v", err)
	}
	if _, err := Load(v); err == nil {
		t.Fatal("Load accepted a config with no brokers or postgres settings")
	}
}
