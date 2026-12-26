package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"Zookeeper/internal/config"
	"Zookeeper/internal/zookeeper"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
	"github.com/spf13/viper"
)

func main() {
	v := viper.New()
	v.SetConfigName("config")
	v.AddConfigPath("./config")
	if err := v.ReadInConfig(); err != nil {
		log.Fatalf("cannot read config (expected ./config/config.yml): %v", err)
	}

	cfg, err := config.Load(v)
	if err != nil {
		log.Fatalf("%v", err)
	}
	level, err := log.ParseLevel(cfg.LogLevel)
	if err != nil {
		log.Fatalf("invalid log_level %q: %v", cfg.LogLevel, err)
	}
	log.SetLevel(level)
	gin.SetMode(gin.ReleaseMode)

	db, err := zookeeper.OpenDB(cfg.Postgres)
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	defer db.Close()

	// SIGINT and SIGTERM cancel ctx, which stops the loops and drains HTTP.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := zookeeper.New(cfg, db).Run(ctx); err != nil {
		log.Fatalf("zookeeper: %v", err)
	}
	log.Info("zookeeper stopped")
}
