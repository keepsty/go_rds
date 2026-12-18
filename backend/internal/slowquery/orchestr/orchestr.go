// Package orchestr 实现慢查询采集器的独立编排入口（阶段 D / D5）：
// 将 cmd/collector 进程的配置加载、实例清单读取、分布式锁互斥、
// 有界并发调度与游标闭环串联起来，驱动 collect 下各数据库采集器。
//
// 与平台进程的关系：collector 独立部署（存储位于独立库 go_rds_slowquery，
// 见 store 包注释），实例清单直接读平台库 insight_instances（与平台同
// 信任边界——本进程持有平台库凭据与 app.secret_key 用于实例密码解密）；
// 后续可改为调 GoRDS API 获取实例清单以解耦平台库直连依赖（设计取舍钉住）。
//
// 游标闭环约定：GetCursor → Fetch → InsertBatch → UpsertCursor，仅当
// Fetch 与 InsertBatch 均成功时才推进游标——InsertBatch 失败而推进游标
// 会丢数据；不推进时下一轮重采同窗口，重复行由 slow_queries 唯一键
// （instance_id + fingerprint + first_seen_ts）幂等去重兜底。
//
// 锁 TTL 约束：lock_ttl_seconds 必须大于 interval_seconds（配置校验强制），
// 且单轮实际采集时长也应显著小于 TTL——单轮无时长上界，极端情况下本轮
// 尚未结束锁已过期，其他实例可在下一轮抢到锁形成并发双跑（幂等键保证
// 不产生重复入库，代价是重复拉取，可接受）；TTL 的主要覆盖场景是采集器
// 崩溃退出未走释放路径的锁残留。
package orchestr

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"github.com/spf13/viper"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"

	commonmodels "github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/slowquery/collect"
	"github.com/keepsty/go_rds/internal/slowquery/models"
	"github.com/keepsty/go_rds/pkg/utils"
)

// ---------- 配置 ----------

// 默认值（Config 各字段为 0/空值时生效，见 applyDefaults）。
const (
	defaultIntervalSeconds = 300
	defaultLookbackMinutes = 10
	defaultBatchLimit      = 200
	defaultLockTTLSeconds  = 600
	defaultLockKey         = "gorods:collector:lock"
	defaultPlatformDBPort  = 3306
)

// DefaultConcurrency 单轮实例采集的有界并发上限。
const DefaultConcurrency = 4

// lockReleaseTimeout 释放分布式锁的短超时：用不受取消影响的 context 派生
// （见 runOnce 的释放注释），超时后由锁 TTL 兜底过期。
const lockReleaseTimeout = 5 * time.Second

// maxBackoffRounds 连续失败退避的跳轮上限（线性退避封顶）。
const maxBackoffRounds = 10

// 初始时间下界的格式（与各采集器 parseCursor 的游标格式对齐）：
//   - ClickHouse：query_start_time 为 DateTime（秒精度墙钟）；
//   - TiDB：游标为 "2006-01-02 15:04:05.000"（毫秒精度，会话时区）；
//   - Doris：time 为 DatetimeV2(3)（毫秒精度墙钟）；
//   - MySQL：游标为 "<服务器启动墙钟微秒估算>:<TIMER_START原始皮秒>:
//     <THREAD_ID>:<EVENT_ID>"，编排层无法离线构造（需服务器启动时刻与
//     皮秒域换算），传空由采集器内置回看窗口（10 分钟）兜底；
//   - Redis：游标为 SLOWLOG 条目 ID，无时间下界概念，传空全量首采
//     （SLOWLOG 为内存环形队列，天然有界）。
const (
	cursorLayoutSec = "2006-01-02 15:04:05"     // ClickHouse
	cursorLayoutMS  = "2006-01-02 15:04:05.000" // TiDB / Doris
)

// AppSecret 实例密码解密密钥段。pkg/utils.Decrypt 从 global.App.Config
// 读取平台密钥，collector 独立部署时由 cmd/collector 将本段注入
// global.App.Config（必须与平台 config.yaml 的 app.secret_key 一致）。
type AppSecret struct {
	SecretKey string `mapstructure:"secret_key"`
}

// PlatformDBConfig 平台库连接配置（读 insight_instances 实例清单）。
type PlatformDBConfig struct {
	Host     string `mapstructure:"host"`
	Port     int    `mapstructure:"port"`
	Database string `mapstructure:"database"`
	Username string `mapstructure:"username"`
	Password string `mapstructure:"password"`
}

// InstanceSpec 显式指定的采集实例。当前仅支持按平台实例主键 ID 过滤；
// 阈值覆盖（threshold_overrides）不支持——慢查询阈值当前为采集器包内
// 常量（如 clickhouse.slowThresholdMS=1000ms），collect.Collector 的
// Fetch 契约不携带阈值参数，per-instance 覆盖属后续演进（需扩展契约
// 并同步评审全部采集器实现），配置不提供 overrides 项避免误导。
type InstanceSpec struct {
	ID uint `mapstructure:"id"`
}

// Config collector 配置（viper 加载 YAML）。
type Config struct {
	App        AppSecret        `mapstructure:"app"`
	PlatformDB PlatformDBConfig `mapstructure:"platform_db"`
	// StorageDSN 独立存储库 DSN（store.Open 用；parseTime 由 Open 强制注入）。
	StorageDSN string `mapstructure:"storage_dsn"`
	// RedisAddr 分布式锁用 Redis 地址；留空则跳过互斥（单实例部署）。
	RedisAddr       string         `mapstructure:"redis_addr"`
	RedisDB         int            `mapstructure:"redis_db"`
	LockKey         string         `mapstructure:"lock_key"`
	LockTTLSeconds  int            `mapstructure:"lock_ttl_seconds"`
	IntervalSeconds int            `mapstructure:"interval_seconds"`
	LookbackMinutes int            `mapstructure:"lookback_minutes"`
	BatchLimit      int            `mapstructure:"batch_limit"`
	MaxSQLLen       int            `mapstructure:"max_sql_len"`
	Instances       []InstanceSpec `mapstructure:"instances"`
	LogLevel        string         `mapstructure:"log_level"`
}

// LoadConfig 从 YAML 文件加载配置并填充默认值、执行校验。
func LoadConfig(path string) (*Config, error) {
	v := viper.New()
	v.SetConfigFile(path)
	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("orchestr: 读取配置文件失败: %w", err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, fmt.Errorf("orchestr: 解析配置失败: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// applyDefaults 零值字段回填默认值。
func (c *Config) applyDefaults() {
	if c.PlatformDB.Port <= 0 {
		c.PlatformDB.Port = defaultPlatformDBPort
	}
	if c.IntervalSeconds <= 0 {
		c.IntervalSeconds = defaultIntervalSeconds
	}
	// lookback <=0 回填默认而非允许 0：CH/Doris 空游标且无初始下界时为
	// 全表扫描，禁止配置出无界首采。
	if c.LookbackMinutes <= 0 {
		c.LookbackMinutes = defaultLookbackMinutes
	}
	if c.BatchLimit <= 0 {
		c.BatchLimit = defaultBatchLimit
	}
	if c.MaxSQLLen <= 0 {
		c.MaxSQLLen = models.DefaultMaxSQLLen
	}
	if c.RedisAddr != "" {
		if c.LockTTLSeconds <= 0 {
			c.LockTTLSeconds = defaultLockTTLSeconds
		}
		if c.LockKey == "" {
			c.LockKey = defaultLockKey
		}
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
}

// validate fail-fast 校验。
func (c *Config) validate() error {
	if c.StorageDSN == "" {
		return fmt.Errorf("orchestr: storage_dsn 必填（独立存储库 DSN）")
	}
	if c.PlatformDB.Host == "" {
		return fmt.Errorf("orchestr: platform_db.host 必填")
	}
	if c.PlatformDB.Database == "" {
		return fmt.Errorf("orchestr: platform_db.database 必填")
	}
	if c.PlatformDB.Username == "" {
		return fmt.Errorf("orchestr: platform_db.username 必填")
	}
	if c.App.SecretKey == "" {
		return fmt.Errorf("orchestr: app.secret_key 必填（实例密码解密依赖，与平台 app.secret_key 一致）")
	}
	if len(c.App.SecretKey) != 32 {
		return fmt.Errorf("orchestr: app.secret_key 必须恰好 32 字符, 当前 %d", len(c.App.SecretKey))
	}
	if c.BatchLimit <= 0 {
		return fmt.Errorf("orchestr: batch_limit 必须为正数, 当前 %d", c.BatchLimit)
	}
	if c.RedisAddr != "" {
		// 锁 TTL 必须覆盖轮询间隔：TTL <= interval 时上轮锁未到期即进入
		// 下轮，互斥语义失效（另一实例可能抢到尚未过期的锁窗口）。
		if c.LockTTLSeconds <= c.IntervalSeconds {
			return fmt.Errorf("orchestr: lock_ttl_seconds(%d) 必须大于 interval_seconds(%d)",
				c.LockTTLSeconds, c.IntervalSeconds)
		}
		// lock_key 留空时已由 applyDefaults 回填 defaultLockKey，无需在此校验。
	}
	return nil
}

// ---------- 依赖接口 ----------

// Store 编排层依赖的存储最小接口（*store.Store 天然满足）。
type Store interface {
	GetCursor(ctx context.Context, instanceID uint) (string, error)
	InsertBatch(ctx context.Context, batch []models.SlowQuery) (inserted int, skipped int, err error)
	UpsertCursor(ctx context.Context, instanceID uint, cursor string) error
}

// InstanceLoader 实例清单来源。生产实现 PlatformDBLoader（平台库直连），
// 后续可替换为 GoRDS API 客户端。
type InstanceLoader interface {
	Load(ctx context.Context) ([]Instance, error)
}

// Lock 分布式锁。Acquire 返回 false 表示锁被其他采集器实例持有（本轮跳过）。
type Lock interface {
	Acquire(ctx context.Context) (bool, error)
	Release(ctx context.Context) error
}

// Instance 编排层视角的平台实例（Password 为密文，解密在 collectOne 内进行）。
type Instance struct {
	ID       uint
	Host     string
	Port     int
	User     string
	Password string // utils.Encrypt 密文
	DbType   string // 与 database.DatabaseType 常量取值一致
	DBNumber int    // Redis 逻辑库编号 0-15；非 Redis 恒为 0
}

// PlatformDBLoader 从平台库 insight_instances 读取实例清单。
type PlatformDBLoader struct {
	db *gorm.DB
}

// NewPlatformDBLoader 创建平台库实例清单加载器（db 由 OpenPlatformDB 打开）。
func NewPlatformDBLoader(db *gorm.DB) *PlatformDBLoader {
	return &PlatformDBLoader{db: db}
}

// Load 读取受支持类型的实例清单。
//
// "启用实例"现状定义：insight_instances 无 enabled/停用列，凡存在且
// db_type ∈ {MySQL, TiDB, ClickHouse, Doris, Redis} 的实例均纳入采集；
// 平台后续增加启用/停用列时在此处叠加过滤条件。
func (l *PlatformDBLoader) Load(ctx context.Context) ([]Instance, error) {
	var rows []commonmodels.InsightInstances
	err := l.db.WithContext(ctx).
		Select("id", "hostname", "port", "user", "password", "db_type", "db_number").
		Where("db_type IN ?", []string{
			string(database.TypeMySQL),
			string(database.TypeTiDB),
			string(database.TypeClickHouse),
			string(database.TypeDoris),
			string(database.TypeRedis),
		}).
		Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("orchestr: 查询 insight_instances 失败: %w", err)
	}

	instances := make([]Instance, 0, len(rows))
	for _, r := range rows {
		instances = append(instances, Instance{
			ID:       uint(r.ID),
			Host:     r.Hostname,
			Port:     r.Port,
			User:     r.User,
			Password: r.Password,
			DbType:   string(r.DbType),
			DBNumber: r.DBNumber,
		})
	}
	return instances, nil
}

// OpenPlatformDB 打开平台库连接（collector 独立部署时的实例清单来源）。
// 参数语义与 bootstrap.InitializeDB 的 DSN 构造约定一致
// （charset=utf8mb4&parseTime=True&loc=Local）。
func OpenPlatformDB(cfg PlatformDBConfig) (*gorm.DB, error) {
	db, err := gorm.Open(gormmysql.Open(buildPlatformDSN(cfg)), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("orchestr: 打开平台库失败: %w", err)
	}
	return db, nil
}

// buildPlatformDSN 构造平台库 DSN。用 mysql.Config.FormatDSN 保证参数
// 齐备。已知限制：go-sql-driver v1.7.1 的 FormatDSN 不转义密码（1.8 起
// 才有 escapeSQLPassword），密码含 '/' 会破坏 DSN 解析；但 ParseDSN 按
// "最后一个 '@'" 切分，含 '@' 的密码可正确往返——与平台 bootstrap
// InitializeDB 的 fmt.Sprintf 拼接行为一致（平台侧同限制）。
func buildPlatformDSN(cfg PlatformDBConfig) string {
	c := mysql.Config{
		User:                 cfg.Username,
		Passwd:               cfg.Password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		DBName:               cfg.Database,
		AllowNativePasswords: true,
	}
	c.Params = map[string]string{"charset": "utf8mb4", "loc": "Local"}
	c.ParseTime = true
	return c.FormatDSN()
}

// ---------- 分布式锁 ----------

// RedisLock 基于 Redis SetNX 的互斥锁：token 随机、释放时原子
// compare-and-del（仅删除自己持有的锁），未释放由 TTL 兜底过期。
type RedisLock struct {
	client *redis.Client
	key    string
	ttl    time.Duration
	token  string
}

// NewRedisLock 创建分布式锁。ttl 必须大于轮询间隔（由 Config.validate 保证）。
func NewRedisLock(client *redis.Client, key string, ttl time.Duration) *RedisLock {
	return &RedisLock{client: client, key: key, ttl: ttl, token: uuid.NewString()}
}

// Acquire SetNX 抢锁；SetNX 出错按未获得处理（由调用方保守跳过本轮）。
func (l *RedisLock) Acquire(ctx context.Context) (bool, error) {
	return l.client.SetNX(ctx, l.key, l.token, l.ttl).Result()
}

// Release 原子 compare-and-del：Lua 脚本保证"读值-比较-删除"无竞态，
// 避免锁已过期被其他实例持有后误删。
func (l *RedisLock) Release(ctx context.Context) error {
	const script = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
	return l.client.Eval(ctx, script, []string{l.key}, l.token).Err()
}

// ---------- 编排器 ----------

// instanceState 实例的连续失败计数与退避跳轮剩余次数。
type instanceState struct {
	failCount     int
	skipRemaining int
}

// Orchestrator 慢查询采集编排器。
type Orchestrator struct {
	cfg        *Config
	log        logrus.FieldLogger
	store      Store
	collectors map[string]collect.Collector // key: db_type
	loader     InstanceLoader
	lock       Lock // nil 表示跳过互斥（单实例部署）

	enabledIDs  map[uint]bool           // cfg.Instances 显式指定的实例 ID（空配置为 nil）
	state       map[uint]*instanceState // 实例失败计数/退避状态
	mu          sync.Mutex
	concurrency int // 单轮有界并发上限（默认 DefaultConcurrency，测试可覆盖）

	// now / decrypt 为 seam：生产为 time.Now / utils.Decrypt，测试注入
	// 确定性替身（decrypt 依赖 global.App.Config 密钥，离线单测必须替身）。
	now     func() time.Time
	decrypt func(cipherBase64 string) (string, error)
}

// New 创建编排器。cfg 应经过 LoadConfig（默认值已填充、校验已通过）。
func New(cfg *Config, log logrus.FieldLogger, st Store,
	collectors map[string]collect.Collector, loader InstanceLoader, lock Lock,
) *Orchestrator {
	var enabledIDs map[uint]bool
	if len(cfg.Instances) > 0 {
		enabledIDs = make(map[uint]bool, len(cfg.Instances))
		for _, spec := range cfg.Instances {
			enabledIDs[spec.ID] = true
		}
	}
	return &Orchestrator{
		cfg:         cfg,
		log:         log,
		store:       st,
		collectors:  collectors,
		loader:      loader,
		lock:        lock,
		enabledIDs:  enabledIDs,
		state:       map[uint]*instanceState{},
		concurrency: DefaultConcurrency,
		now:         time.Now,
		decrypt:     utils.Decrypt,
	}
}

// Run 采集主循环：启动即执行首轮，此后按 interval_seconds 轮询。
// ctx 取消（SIGTERM/SIGINT）后：进行中的一轮等待完成（采集器内部感知
// ctx 提前失败，游标不会误推进），随后循环退出并返回 nil（优雅退出非错误）。
func (o *Orchestrator) Run(ctx context.Context) error {
	o.log.Info(fmt.Sprintf("慢查询采集循环启动: interval=%ds lookback=%dmin batch_limit=%d concurrency=%d lock=%v",
		o.cfg.IntervalSeconds, o.cfg.LookbackMinutes, o.cfg.BatchLimit, o.concurrency, o.lock != nil))

	o.runOnce(ctx)
	ticker := time.NewTicker(time.Duration(o.cfg.IntervalSeconds) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			o.log.Info("收到退出信号，采集循环退出")
			return nil
		case <-ticker.C:
			o.runOnce(ctx)
		}
	}
}

// runOnce 执行一轮采集：锁互斥 → 读实例清单 → 过滤 → 有界并发逐实例采集。
// 单实例失败不影响其他实例；整体失败（锁/清单）记日志跳过本轮。
func (o *Orchestrator) runOnce(ctx context.Context) {
	if o.lock != nil {
		ok, err := o.lock.Acquire(ctx)
		if err != nil {
			// 保守策略：锁状态不可知时宁可少采一轮（下一轮重采由幂等键
			// 去重兜底），不可越过互斥语义。
			o.log.WithError(err).Error("orchestr: 分布式锁获取失败，跳过本轮")
			return
		}
		if !ok {
			o.log.Info("orchestr: 未获得分布式锁（其他采集器实例持有），跳过本轮")
			return
		}
		defer func() {
			// ctx 可能已取消（SIGTERM 优雅退出）：释放必须改用不受取消影响
			// 的 context 派生短超时 ctx——已取消 ctx 调 Redis 必然 context
			// canceled，锁将滞留至 TTL 过期（最长 lock_ttl_seconds），每次
			// 带锁部署重启都会引入同长度的采集空窗（其他实例 SetNX 拿不到
			// 锁而整轮跳过）。
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lockReleaseTimeout)
			defer cancel()
			if err := o.lock.Release(releaseCtx); err != nil {
				o.log.WithError(err).Warn("orchestr: 分布式锁释放失败（将由 TTL 兜底过期）")
			}
		}()
	}

	instances, err := o.loader.Load(ctx)
	if err != nil {
		o.log.WithError(err).Error("orchestr: 读取实例清单失败，跳过本轮")
		return
	}

	selected, filteredOut, skippedBackoff := o.selectInstances(instances)

	var success, failed int64
	sem := make(chan struct{}, o.concurrency)
	var wg sync.WaitGroup
	for _, inst := range selected {
		wg.Add(1)
		go func(inst Instance) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if o.collectOne(ctx, inst) {
				atomic.AddInt64(&success, 1)
			} else {
				atomic.AddInt64(&failed, 1)
			}
		}(inst)
	}
	wg.Wait()

	// 轮级汇总（运维评估采集规模与故障面）。
	o.log.Info(fmt.Sprintf("orchestr: 本轮采集汇总: 实例清单=%d 纳入=%d（显式过滤剔除=%d 退避跳过=%d）成功=%d 失败=%d",
		len(instances), len(selected), filteredOut, skippedBackoff, atomic.LoadInt64(&success), atomic.LoadInt64(&failed)))
}

// selectInstances 过滤实例：显式指定 cfg.Instances 时只保留列出的 ID；
// 处于退避跳轮期的实例本轮跳过（计数递减）。返回纳入采集的实例、
// 因显式配置被剔除的个数与因退避被跳过的个数。
func (o *Orchestrator) selectInstances(instances []Instance) (selected []Instance, filteredOut, skippedBackoff int) {
	selected = make([]Instance, 0, len(instances))
	for _, inst := range instances {
		if o.enabledIDs != nil && !o.enabledIDs[inst.ID] {
			filteredOut++
			continue
		}
		o.mu.Lock()
		st := o.state[inst.ID]
		if st == nil {
			st = &instanceState{}
			o.state[inst.ID] = st
		}
		skip := st.skipRemaining > 0
		if skip {
			st.skipRemaining--
		}
		o.mu.Unlock()
		if skip {
			o.log.WithFields(logrus.Fields{"instance_id": inst.ID, "db_type": inst.DbType}).
				Info("orchestr: 实例处于失败退避期，本轮跳过")
			skippedBackoff++
			continue
		}
		selected = append(selected, inst)
	}
	return selected, filteredOut, skippedBackoff
}

// collectOne 单实例闭环：GetCursor →（空游标时构造初始下界）→ 解密密码 →
// Fetch → InsertBatch → UpsertCursor。任一步失败记日志、失败计数 +1 进入
// 退避，游标不推进；返回本轮该实例是否采集成功（供轮级汇总统计）。
func (o *Orchestrator) collectOne(ctx context.Context, inst Instance) bool {
	log := o.log.WithFields(logrus.Fields{"instance_id": inst.ID, "db_type": inst.DbType})

	coll, ok := o.collectors[inst.DbType]
	if !ok {
		o.fail(inst, fmt.Errorf("无可用采集器（db_type=%q 不受支持或未注册）", inst.DbType))
		return false
	}

	cursor, err := o.store.GetCursor(ctx, inst.ID)
	if err != nil {
		o.fail(inst, fmt.Errorf("读取游标失败: %w", err))
		return false
	}
	if cursor == "" {
		// 首采：按 db_type 游标语义构造初始时间下界（映射见 cursorLayout
		// 常量注释）；MySQL/Redis 传空（各自原因见注释）。
		cursor = o.initialCursor(inst.DbType)
	}

	password, err := o.decrypt(inst.Password)
	if err != nil {
		o.fail(inst, fmt.Errorf("实例密码解密失败（请检查 collector 配置的 app.secret_key 与平台是否一致）: %w", err))
		return false
	}

	ccfg := database.ConnectionConfig{
		InstanceID: inst.ID,
		Host:       inst.Host,
		Port:       inst.Port,
		User:       inst.User,
		Password:   password,
		// Redis 用 Schema 承载 db_number 数字串（collect/redis D3c 契约）；
		// 其他类型慢查询采集与连接库无关，留空。
		Schema: schemaFor(inst.DbType, inst.DBNumber),
	}

	events, next, err := coll.Fetch(ctx, ccfg, cursor, o.cfg.BatchLimit)
	if err != nil {
		o.fail(inst, fmt.Errorf("采集失败: %w", err))
		return false
	}

	if len(events) > 0 {
		// InsertBatch 失败时游标不推进：下一轮重采同窗口，重复行由
		// slow_queries 唯一键幂等去重（见包注释游标闭环约定）。
		inserted, skipped, err := o.store.InsertBatch(ctx, events)
		if err != nil {
			o.fail(inst, fmt.Errorf("写入存储失败（游标不推进，下轮重采幂等去重）: %w", err))
			return false
		}
		log.Info(fmt.Sprintf("orchestr: 批次入库 inserted=%d skipped=%d", inserted, skipped))
	}

	if err := o.store.UpsertCursor(ctx, inst.ID, next); err != nil {
		o.fail(inst, fmt.Errorf("保存游标失败: %w", err))
		return false
	}

	o.succeed(inst, log, len(events), next)
	return true
}

// initialCursor 首采初始时间下界映射（空游标时调用）。
func (o *Orchestrator) initialCursor(dbType string) string {
	lower := o.now().Add(-time.Duration(o.cfg.LookbackMinutes) * time.Minute)
	switch database.DatabaseType(dbType) {
	case database.TypeTiDB, database.TypeDoris:
		return lower.Format(cursorLayoutMS)
	case database.TypeClickHouse:
		return lower.Format(cursorLayoutSec)
	default:
		// MySQL：游标含服务器启动时刻估算（皮秒域），编排层无法离线构造，
		// 传空由采集器内置回看窗口兜底；Redis：条目 ID 语义无时间下界。
		return ""
	}
}

// schemaFor ConnectionConfig.Schema 映射：Redis 承载 db_number 数字串
// （collect/redis 的 D3c 契约——Fetch 契约无库编号参数，借 Schema 字段
// 传递）；其余类型留空。
func schemaFor(dbType string, dbNumber int) string {
	if database.DatabaseType(dbType) == database.TypeRedis {
		return strconv.Itoa(dbNumber)
	}
	return ""
}

// fail 实例采集失败：计数 +1 并按线性退避设定跳轮数（第 n 次连续失败
// 跳过后续 min(n, maxBackoffRounds) 轮），成功后清零——避免对持续故障
// 的实例每轮重试打满超时。
func (o *Orchestrator) fail(inst Instance, err error) {
	o.mu.Lock()
	st := o.state[inst.ID]
	if st == nil {
		st = &instanceState{}
		o.state[inst.ID] = st
	}
	st.failCount++
	st.skipRemaining = min(st.failCount, maxBackoffRounds)
	// 锁内拷贝到局部变量再打日志：不依赖锁外读取共享状态（消除未来
	// 并发改动下的数据竞争脆弱性）。
	failCount, backoff := st.failCount, st.skipRemaining
	o.mu.Unlock()

	o.log.WithFields(logrus.Fields{"instance_id": inst.ID, "db_type": inst.DbType}).
		WithError(err).Error(fmt.Sprintf("orchestr: 实例采集失败（连续第 %d 次，退避跳过后续 %d 轮）", failCount, backoff))
}

// succeed 实例采集成功：清零失败计数与退避。
func (o *Orchestrator) succeed(inst Instance, log logrus.FieldLogger, events int, next string) {
	o.mu.Lock()
	if st := o.state[inst.ID]; st != nil {
		st.failCount = 0
		st.skipRemaining = 0
	}
	o.mu.Unlock()
	log.Info(fmt.Sprintf("orchestr: 采集完成 events=%d cursor=%q", events, next))
}
