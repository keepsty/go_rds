package services

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/keepsty/go_rds/internal/cluster/dao/mysql"
	"github.com/keepsty/go_rds/internal/cluster/models"
	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/redis/go-redis/v9"
)

// ---------- 常量 ----------

const (
	// TablesSizeDefaultCron 默认调度：每日 2 点采集快照。
	TablesSizeDefaultCron = "0 2 * * *"
	// TablesSizeDefaultDays 接口默认返回天数。
	TablesSizeDefaultDays = 7
	// TablesSizeMaxDays 接口返回天数上限（与默认保留期一致）。
	TablesSizeMaxDays = 90
	// TablesSizeDefaultRetentionDays 快照默认保留天数。
	TablesSizeDefaultRetentionDays = 90
	// TablesSizeDefaultTimeoutSeconds 单实例建连与查询默认超时秒数。
	TablesSizeDefaultTimeoutSeconds = 10
	// tablesSizeLockKey / tablesSizeLockTTL 多副本防重锁：一轮采集秒级~分钟级，
	// TTL 取 30 分钟兜底异常进程残留（对齐 inspection 轮锁口径）。
	tablesSizeLockKey = "cluster:tables_size:collect_lock"
	tablesSizeLockTTL = 30 * time.Minute
	// tablesSizeConcurrency 单轮采集有界并发数。
	tablesSizeConcurrency = 2
)

// tablesSizeSchemaFilter information_schema 采集时排除的系统库。
const tablesSizeSchemaFilter = "('information_schema','mysql','performance_schema','sys')"

// ---------- seams ----------

// tablesSizeLock Redis SetNX 互斥锁 seam：测试注入 fake；生产由
// redisTablesSizeLock 适配 global.App.Redis（go-redis 返回值语义转换）。
type tablesSizeLock interface {
	SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error)
	Del(ctx context.Context, key string) error
}

// redisTablesSizeLock go-redis 客户端适配器。
type redisTablesSizeLock struct {
	client *redis.Client
}

func (l *redisTablesSizeLock) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error) {
	return l.client.SetNX(ctx, key, value, expiration).Result()
}

func (l *redisTablesSizeLock) Del(ctx context.Context, key string) error {
	return l.client.Del(ctx, key).Err()
}

// tablesSizeLogFunc 日志 seam：生产接 global.App.Log，测试注入收集器。
type tablesSizeLogFunc func(format string, args ...interface{})

// tablesSizeCollector 单实例采集 seam：生产为 collectInstanceTablesSize
// （真实 MySQL 连接），测试注入 fake 离线验证编排逻辑。
type tablesSizeCollector func(ctx context.Context, target *TablesSizeTarget, timeoutSeconds int) ([]*models.TableSizeSnapshot, error)

// TablesSizeTarget 待采集实例的完整连接信息（凭据已解密）。
type TablesSizeTarget struct {
	InstanceID     int64
	ServiceGroupID int64
	Port           int64
	Host           string
	User           string
	Password       string
}

// tablesSizeDeps 一轮采集的全部依赖（生产由 RunTablesSizeCollection 组装，
// 测试注入 fake 离线可测）。
type tablesSizeDeps struct {
	Cfg           config.TablesSize
	Lock          tablesSizeLock
	EnsureTable   func() error
	ListInstances func() ([]*mysql.InstanceHostRef, error)
	ListCreds     func(hosts []string) ([]mysql.InsightInstanceCred, error)
	Decrypt       func(cipherBase64 string) (string, error)
	Collect       tablesSizeCollector
	Upsert        func(rows []*models.TableSizeSnapshot) error
	DeleteBefore  func(before time.Time) (int64, error)
	Log           tablesSizeLogFunc
	Now           func() time.Time
}

// ---------- 生产入口 ----------

// RunTablesSizeCollection 快照采集生产入口（bootstrap/cron 注册调用）：
// config.tables_size.enabled=false 时 no-op；Redis SetNX 互斥；遍历全部
// 状态正常实例有界并发采集，单实例失败记日志继续，完成后清理过期快照。
func RunTablesSizeCollection() {
	cfg := global.App.Config.TablesSize
	deps := tablesSizeDeps{
		Cfg:           cfg,
		Lock:          &redisTablesSizeLock{client: global.App.Redis},
		EnsureTable:   mysql.EnsureTablesSizeTable,
		ListInstances: mysql.GetInstancesForTablesSize,
		ListCreds:     mysql.GetInsightInstanceCredentialsByHostnames,
		Decrypt:       utils.Decrypt,
		Collect:       collectInstanceTablesSize,
		Upsert:        mysql.UpsertTableSizeSnapshots,
		DeleteBefore:  mysql.DeleteExpiredTableSizeSnapshots,
		Log: func(format string, args ...interface{}) {
			global.App.Log.Infof(format, args...)
		},
		Now: time.Now,
	}
	runTablesSizeRound(context.Background(), deps)
}

// ---------- 采集编排（离线可测核心） ----------

// runTablesSizeRound 一轮采集核心：
//
//	锁互斥（多副本防重）→ 懒建表 → 实例清单 → 凭据映射（复用 E2a
//	matchInsightInstanceID 逻辑）→ 有界并发逐实例采集 → UPSERT 落库 →
//	过期清理。
//
// 失败语义：单实例失败/凭据映射不到均记日志跳过继续（本轮缺数，下一轮
// 自然重试），不阻塞其他实例；锁获取失败整体跳过本轮。
func runTablesSizeRound(ctx context.Context, deps tablesSizeDeps) {
	log := deps.Log
	if log == nil {
		log = func(string, ...interface{}) {}
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	start := now()

	// 锁互斥：上一轮未结束跳过本轮。
	if deps.Lock != nil {
		ok, err := deps.Lock.SetNX(ctx, tablesSizeLockKey, "1", tablesSizeLockTTL)
		if err != nil {
			log("库表快照采集锁获取失败（本轮跳过）: %v", err)
			return
		}
		if !ok {
			log("上一轮库表快照采集未结束，本轮跳过（锁: %s）", tablesSizeLockKey)
			return
		}
		defer func() {
			_ = deps.Lock.Del(ctx, tablesSizeLockKey)
		}()
	}

	// 懒建表：首次采集前确保快照表存在（失败整轮终止，下轮重试）。
	if deps.EnsureTable != nil {
		if err := deps.EnsureTable(); err != nil {
			log("库表快照采集终止（建表失败）: %v", err)
			return
		}
	}

	targets := buildTablesSizeTargets(deps, log)
	if len(targets) == 0 {
		log("库表快照采集：无可用采集目标（实例清单为空或凭据均未映射），耗时 %s", now().Sub(start))
		return
	}

	// 超时与并发：单实例建连+查询统一超时（默认 10s），有界并发 2。
	timeout := deps.Cfg.TimeoutSeconds
	if timeout <= 0 {
		timeout = TablesSizeDefaultTimeoutSeconds
	}
	collectCtx, cancel := context.WithTimeout(ctx, time.Duration(len(targets))*time.Duration(timeout)*time.Second)
	defer cancel()

	// 有界并发采集 + 逐实例落库。
	var (
		wg       sync.WaitGroup
		sem      = make(chan struct{}, tablesSizeConcurrency)
		mu       sync.Mutex
		okCnt    int
		failCnt  int
		totalCnt int
	)
	for _, t := range targets {
		wg.Add(1)
		go func(target *TablesSizeTarget) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			instCtx, instCancel := context.WithTimeout(collectCtx, time.Duration(timeout)*time.Second)
			defer instCancel()

			rows, err := deps.Collect(instCtx, target, timeout)
			if err != nil {
				mu.Lock()
				failCnt++
				mu.Unlock()
				log("库表快照采集实例失败（跳过继续）: instance_id=%d host=%s:%d err=%v",
					target.InstanceID, target.Host, target.Port, err)
				return
			}
			if deps.Upsert != nil {
				if err := deps.Upsert(rows); err != nil {
					mu.Lock()
					failCnt++
					mu.Unlock()
					log("库表快照落库失败: instance_id=%d rows=%d err=%v",
						target.InstanceID, len(rows), err)
					return
				}
			}
			mu.Lock()
			okCnt++
			totalCnt += len(rows)
			mu.Unlock()
		}(t)
	}
	wg.Wait()

	// 过期清理：默认保留 90 天，采集时顺带删除。
	retention := deps.Cfg.RetentionDays
	if retention <= 0 {
		retention = TablesSizeDefaultRetentionDays
	}
	before := truncateSnapshotDate(now()).AddDate(0, 0, -retention)
	if deps.DeleteBefore != nil {
		if deleted, err := deps.DeleteBefore(before); err != nil {
			log("过期快照清理失败（不影响本轮结果）: %v", err)
		} else if deleted > 0 {
			log("过期快照清理完成: before=%s deleted=%d", before.Format("2006-01-02"), deleted)
		}
	}

	log("库表快照采集完成: targets=%d ok=%d failed=%d rows=%d 耗时=%s",
		len(targets), okCnt, failCnt, totalCnt, now().Sub(start))
}

// buildTablesSizeTargets 组装采集目标：
// 全部状态正常实例（database_instance×hosts）→ 按 hostname（回退 ip）+port
// 匹配平台实例凭据（insight_instances，复用 E2a matchInsightInstanceID 配对
// 逻辑）→ AES 解密密码。映射不到或解密失败的实例跳过并记日志。
func buildTablesSizeTargets(deps tablesSizeDeps, log tablesSizeLogFunc) []*TablesSizeTarget {
	if deps.ListInstances == nil || deps.ListCreds == nil || deps.Decrypt == nil {
		return nil
	}
	instances, err := deps.ListInstances()
	if err != nil {
		log("库表快照采集终止（实例清单查询失败）: %v", err)
		return nil
	}
	if len(instances) == 0 {
		return nil
	}

	// 批量收集 hostname+ip（与 E2a fillInsightInstanceID 相同的去重口径）。
	seen := make(map[string]struct{}, len(instances)*2)
	hosts := make([]string, 0, len(instances)*2)
	for _, row := range instances {
		for _, h := range []string{row.Hostname, row.IP} {
			if h == "" {
				continue
			}
			if _, ok := seen[h]; ok {
				continue
			}
			seen[h] = struct{}{}
			hosts = append(hosts, h)
		}
	}
	creds, err := deps.ListCreds(hosts)
	if err != nil {
		log("库表快照采集终止（平台实例凭据查询失败）: %v", err)
		return nil
	}

	// 复用 E2a 的匹配逻辑：凭据行转 InsightInstanceRef 后按 hostname 优先、
	// ip 回退 + port 精确配对（只读调用，不改其行为）。
	refs := make([]mysql.InsightInstanceRef, 0, len(creds))
	credByID := make(map[uint64]mysql.InsightInstanceCred, len(creds))
	for _, c := range creds {
		refs = append(refs, mysql.InsightInstanceRef{ID: c.ID, Hostname: c.Hostname, Port: c.Port})
		credByID[c.ID] = c
	}

	targets := make([]*TablesSizeTarget, 0, len(instances))
	for _, inst := range instances {
		id := matchInsightInstanceID(inst.Hostname, inst.IP, inst.Port, refs)
		if id == 0 {
			log("库表快照采集跳过实例（未接入平台，无凭据）: instance_id=%d sg_id=%d %s:%d",
				inst.ID, inst.ServiceGroupID, inst.Hostname, inst.Port)
			continue
		}
		cred, ok := credByID[id]
		if !ok {
			log("库表快照采集跳过实例（凭据缺失）: instance_id=%d insight_id=%d", inst.ID, id)
			continue
		}
		password, err := deps.Decrypt(cred.Password)
		if err != nil {
			log("库表快照采集跳过实例（密码解密失败）: instance_id=%d insight_id=%d err=%v",
				inst.ID, id, err)
			continue
		}
		// 连接地址：hostname 优先，为空（凭据经 IP 匹配成功的场景）回退 IP。
		host := inst.Hostname
		if host == "" {
			host = inst.IP
		}
		targets = append(targets, &TablesSizeTarget{
			InstanceID:     inst.ID,
			ServiceGroupID: inst.ServiceGroupID,
			Port:           inst.Port,
			Host:           host,
			User:           cred.User,
			Password:       password,
		})
	}
	return targets
}

// truncateSnapshotDate 归一到当日零点（DATE 精度）。
func truncateSnapshotDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// ---------- 单实例采集（真实连接） ----------

// collectInstanceTablesSize 连接目标实例执行 information_schema 查询并组装当日
// 快照行（不落库，落库由编排层统一 UPSERT）。
//
// 驱动为 go-sql-driver（go.mod 既有依赖，blank import 见 models/mysql_databases.go）；
// 建连/读超时由 DSN timeout/readTimeout 参数与 ctx 双重约束。
// 相比规格中的示例查询追加 table_type='BASE TABLE' 过滤：视图行
// data_length 为 NULL，排除视图避免噪声行。
func collectInstanceTablesSize(ctx context.Context, target *TablesSizeTarget, timeoutSeconds int) ([]*models.TableSizeSnapshot, error) {
	if timeoutSeconds <= 0 {
		timeoutSeconds = TablesSizeDefaultTimeoutSeconds
	}
	tmo := strconv.Itoa(timeoutSeconds) + "s"
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/?charset=utf8mb4&parseTime=True&loc=Local&timeout=%s&readTimeout=%s",
		target.User, target.Password, target.Host, target.Port, tmo, tmo)
	handle, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开连接失败: %w", err)
	}
	defer handle.Close()

	query := `SELECT table_schema, table_name,
		COALESCE(data_length + index_length, 0) AS bytes,
		COALESCE(table_rows, 0) AS table_rows
		FROM information_schema.tables
		WHERE table_type = 'BASE TABLE'
		  AND table_schema NOT IN ` + tablesSizeSchemaFilter
	result, err := handle.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("查询 information_schema 失败: %w", err)
	}
	defer result.Close()

	snapshotDate := truncateSnapshotDate(time.Now())
	rows := make([]*models.TableSizeSnapshot, 0, 256)
	for result.Next() {
		var schema, table string
		var bytes, tableRows int64
		if err := result.Scan(&schema, &table, &bytes, &tableRows); err != nil {
			return nil, fmt.Errorf("扫描快照行失败: %w", err)
		}
		rows = append(rows, &models.TableSizeSnapshot{
			InstanceID:   target.InstanceID,
			TableSchema:  schema,
			TableName:    table,
			DataBytes:    bytes,
			TableRows:    tableRows,
			SnapshotDate: snapshotDate,
		})
	}
	if err := result.Err(); err != nil {
		return nil, fmt.Errorf("遍历快照行失败: %w", err)
	}
	return rows, nil
}

// ---------- 监控（Grafana） ----------

// buildGrafanaURL 拼接集群监控页跳转地址（简单模板拼接）：
//
//	{grafana_base_url}/d/mysql-cluster/mysql-cluster?orgId=1&var-cluster={集群名}
//
// 注意：Grafana 侧需允许 iframe 嵌入（grafana.ini 配置 allow_embedding = true），
// 且需已建好以 var-cluster 变量过滤的 MySQL 数据源看板（uid: mysql-cluster）。
// base 为空表示未配置监控（返回空串，前端显示"未配置监控"）。
func buildGrafanaURL(base, clusterName string) string {
	base = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(base), "/"))
	if base == "" {
		return ""
	}
	return base + "/d/mysql-cluster/mysql-cluster?orgId=1&var-cluster=" + url.QueryEscape(clusterName)
}

// GetClusterMonitor 集群监控跳转地址（config.monitor.grafana_base_url 为空返回空串）。
// 集群名查询失败/为空时回退用集群 ID 拼参数，保证链接可用。
func GetClusterMonitor(id int64) (string, error) {
	base := global.App.Config.Monitor.GrafanaBaseURL
	if strings.TrimSpace(base) == "" {
		return "", nil
	}
	name := ""
	details, err := mysql.GetClusterByID(id)
	if err != nil {
		global.App.Log.Warnf("查询集群名失败（Grafana 链接回退用集群 ID）: id=%d err=%v", id, err)
	} else if len(details) > 0 {
		name = details[0].SGName
	}
	if name == "" {
		name = strconv.FormatInt(id, 10)
	}
	return buildGrafanaURL(base, name), nil
}

// ---------- 查询编排（API） ----------

// GetClusterTablesSize 集群库表数据量与每日趋势：
// 当前量（最近快照日按库聚合）+ 按天趋势（总字节）+ 按库拆分序列。
// days 为趋势回溯天数（[latest-(days-1), latest]），默认 7、上限 90。
// 集群尚无快照时返回空结构（snapshot_date 为空串），不报错。
func GetClusterTablesSize(servicegroupID int64, days int) (*models.TablesSizeResponse, error) {
	// 懒建表：首次查询时快照表可能尚未建立（采集未启用/未到首轮）。
	if err := mysql.EnsureTablesSizeTable(); err != nil {
		return nil, err
	}

	resp := &models.TablesSizeResponse{
		Current: make([]*models.SchemaSizeCurrent, 0),
		Trend:   make([]*models.DaySizePoint, 0),
		Series:  make([]*models.SchemaDaySizePoint, 0),
	}

	latest, ok, err := mysql.GetLatestSnapshotDate(servicegroupID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return resp, nil
	}
	resp.SnapshotDate = latest.Format("2006-01-02")

	if days <= 0 {
		days = TablesSizeDefaultDays
	}
	if days > TablesSizeMaxDays {
		days = TablesSizeMaxDays
	}
	fromDate := truncateSnapshotDate(latest).AddDate(0, 0, -(days - 1))

	if resp.Current, err = mysql.GetSchemaSizeCurrent(servicegroupID, latest); err != nil {
		return nil, err
	}
	if resp.Trend, err = mysql.GetDaySizeTrend(servicegroupID, fromDate); err != nil {
		return nil, err
	}
	if resp.Series, err = mysql.GetSchemaDaySizeTrend(servicegroupID, fromDate); err != nil {
		return nil, err
	}
	return resp, nil
}
