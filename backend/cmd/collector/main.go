// collector 慢查询采集器独立入口（阶段 D / D5）。
//
// 与平台进程（cmd/main.go）独立部署：直连平台库读实例清单、独立库
// go_rds_slowquery 存储采集结果，按 interval_seconds 轮询采集全部受支持
// 实例（MySQL/TiDB/ClickHouse/Doris/Redis）的慢查询事件。
//
// 启动：collector -config collector.yaml
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	slowclickhouse "github.com/keepsty/go_rds/internal/slowquery/collect/clickhouse"
	slowdoris "github.com/keepsty/go_rds/internal/slowquery/collect/doris"
	slowmysql "github.com/keepsty/go_rds/internal/slowquery/collect/mysql"
	slowredis "github.com/keepsty/go_rds/internal/slowquery/collect/redis"
	slowtidb "github.com/keepsty/go_rds/internal/slowquery/collect/tidb"
	"github.com/keepsty/go_rds/internal/slowquery/orchestr"
	"github.com/keepsty/go_rds/internal/slowquery/store"
)

// Build information injected by -ldflags during build
var (
	Version   string
	BuildTime string
	GitCommit string
	GitBranch string
)

func main() {
	var configFile string
	var showVersion bool

	flag.StringVar(&configFile, "config", "collector.yaml", "config file path (required)")
	flag.BoolVar(&showVersion, "version", false, "show version and exit")
	flag.Parse()

	if showVersion {
		printVersion()
		return
	}

	if _, err := os.Stat(configFile); os.IsNotExist(err) {
		fmt.Printf("Config file %s does not exist. Use -config to specify the config file path.\n", configFile)
		os.Exit(1)
	}

	cfg, err := orchestr.LoadConfig(configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "加载配置失败: %v\n", err)
		os.Exit(1)
	}

	log := newLogger(cfg.LogLevel)

	// pkg/utils.Decrypt 的 AES 密钥取自 global.App.Config（平台约定），
	// collector 独立部署时在进程内注入，必须与平台 app.secret_key 一致。
	global.App.Config.App.SECRET_KEY = cfg.App.SecretKey

	st, err := store.Open(cfg.StorageDSN, store.WithMaxSQLLen(cfg.MaxSQLLen))
	if err != nil {
		log.WithError(err).Error("初始化慢查询存储失败")
		os.Exit(1)
	}
	defer func() { _ = st.Close() }()

	pdb, err := orchestr.OpenPlatformDB(cfg.PlatformDB)
	if err != nil {
		log.WithError(err).Error("连接平台库失败")
		os.Exit(1)
	}
	// 平台库连接生命周期与进程一致，进程退出即释放，无需显式 Close。
	loader := orchestr.NewPlatformDBLoader(pdb)

	// RedisAddr 留空：单实例部署跳过分布式锁互斥（lock 为 nil）。
	var lock orchestr.Lock
	if cfg.RedisAddr != "" {
		rdb := redis.NewClient(&redis.Options{
			Addr: cfg.RedisAddr,
			DB:   cfg.RedisDB,
		})
		defer func() { _ = rdb.Close() }()
		lock = orchestr.NewRedisLock(rdb, cfg.LockKey,
			time.Duration(cfg.LockTTLSeconds)*time.Second)
	}

	collectors := map[string]collect.Collector{
		string(database.TypeMySQL):      slowmysql.New(),
		string(database.TypeTiDB):       slowtidb.New(),
		string(database.TypeClickHouse): slowclickhouse.New(),
		string(database.TypeDoris):      slowdoris.New(),
		string(database.TypeRedis):      slowredis.New(),
	}

	orch := orchestr.New(cfg, log, st, collectors, loader, lock)

	// 优雅退出：SIGTERM/SIGINT → ctx 取消，进行中的一轮等待完成后退出。
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := orch.Run(ctx); err != nil {
		log.WithError(err).Error("采集循环异常退出")
		os.Exit(1)
	}
	log.Info("collector 已退出")
}

func newLogger(level string) *logrus.Logger {
	logger := logrus.New()
	logger.SetFormatter(&logrus.TextFormatter{FullTimestamp: true})
	switch strings.ToLower(level) {
	case "debug":
		logger.SetLevel(logrus.DebugLevel)
	case "warn":
		logger.SetLevel(logrus.WarnLevel)
	case "error":
		logger.SetLevel(logrus.ErrorLevel)
	default:
		logger.SetLevel(logrus.InfoLevel)
	}
	return logger
}

func printVersion() {
	fmt.Println("GoRDS Collector")
	if Version != "" {
		fmt.Printf("Version:    %s\n", Version)
	} else {
		fmt.Println("Version:    dev")
	}
	if BuildTime != "" {
		fmt.Printf("BuildTime:  %s\n", BuildTime)
	}
	if GitCommit != "" {
		fmt.Printf("GitCommit:  %s\n", GitCommit)
	}
	if GitBranch != "" {
		fmt.Printf("GitBranch:  %s\n", GitBranch)
	}
}
