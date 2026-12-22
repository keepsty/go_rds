package config

type App struct {
	ListenAddress string `mapstructure:"listen_address" json:"listen_address" yaml:"listen_address"`
	Environment   string `mapstructure:"environment" json:"environment" yaml:"environment"`
	SECRET_KEY    string `mapstructure:"secret_key" json:"secret_key" yaml:"secret_key"`
}

type Crontab struct {
	SyncDBMetas string `mapstructure:"sync_db_metas" json:"sync_db_metas" yaml:"sync_db_metas"`
}

type Log struct {
	Level   string `mapstructure:"level" json:"level" yaml:"level"`
	RootDir string `mapstructure:"root_dir" json:"root_dir" yaml:"root_dir"`
}

type Database struct {
	Driver          string `mapstructure:"driver" json:"driver" yaml:"driver"`
	Host            string `mapstructure:"host" json:"host" yaml:"host"`
	Port            int    `mapstructure:"port" json:"port" yaml:"port"`
	Database        string `mapstructure:"database" json:"database" yaml:"database"`
	UserName        string `mapstructure:"username" json:"username" yaml:"username"`
	Password        string `mapstructure:"password" json:"password" yaml:"password"`
	Charset         string `mapstructure:"charset" json:"charset" yaml:"charset"`
	MaxIdleConns    int    `mapstructure:"max_idle_conns" json:"max_idle_conns" yaml:"max_idle_conns"`
	MaxOpenConns    int    `mapstructure:"max_open_conns" json:"max_open_conns" yaml:"max_open_conns"`
	ConnMaxIdleTime int    `mapstructure:"conn_max_idle_time" json:"conn_max_idle_time" yaml:"conn_max_idle_time"`
	ConnMaxLifetime int    `mapstructure:"conn_max_life_time" json:"conn_max_life_time" yaml:"conn_max_life_time"`
}

type Redis struct {
	Host     string `mapstructure:"host" json:"host" yaml:"host"`
	Port     int    `mapstructure:"port" json:"port" yaml:"port"`
	DB       int    `mapstructure:"db" json:"db" yaml:"db"`
	Password string `mapstructure:"password" json:"password" yaml:"password"`
}

type Das struct {
	MaxExecutionTime  uint64 `mapstructure:"max_execution_time" json:"max_execution_time" yaml:"max_execution_time"`
	DefaultReturnRows uint64 `mapstructure:"default_return_rows" json:"default_return_rows" yaml:"default_return_rows"`
	MaxReturnRows     uint64 `mapstructure:"max_return_rows" json:"max_return_rows" yaml:"max_return_rows"`
}

type Ghost struct {
	Path string   `mapstructure:"path" json:"path" yaml:"path"`
	Args []string `mapstructure:"args" json:"args" yaml:"args"`
}

// BackupTool 备份外部工具定义（阶段 F2 备份工具矩阵执行器）。
// Path 为 binary 绝对路径，Args 为参数模板（支持占位符：
// {host} {port} {user} {db} {backup_dir} {date} {password}）。
// binary 只能来自 config 注册，不接受请求传入（防注入红线）。
type BackupTool struct {
	Path string   `mapstructure:"path" json:"path" yaml:"path"`
	Args []string `mapstructure:"args" json:"args" yaml:"args"`
}

// BackupTools 备份工具矩阵配置段。
//
// 凭据注入选型（不落日志为红线）：
//   - mysqldump/xtrabackup 基于 libmysqlclient，原生读取 MYSQL_PWD 环境变量 →
//     执行器统一经环境变量注入密码，参数模板不出现密码（/proc cmdline 无泄漏）；
//   - dumpling/br 为 Go 实现，不读 MYSQL_PWD → 模板用 {password} 占位注入参数，
//     执行器渲染日志/采集输出时统一脱敏（MaskBackupCommand + 输出密码擦除），
//     命令不落盘，属本期可接受方案，后续可演进为 --password-file / config-file。
type BackupTools struct {
	// TimeoutSeconds 单次备份命令超时（秒），缺省 7200（2h）
	TimeoutSeconds int `mapstructure:"timeout_seconds" json:"timeout_seconds" yaml:"timeout_seconds"`
	// RedisDataDir Redis 实例 RDB 数据目录（BGSAVE 后 dump.rdb 落盘路径，记录 backup_path 用）
	RedisDataDir string `mapstructure:"redis_data_dir" json:"redis_data_dir" yaml:"redis_data_dir"`

	MySQLMysqldump  BackupTool `mapstructure:"mysql_mysqldump" json:"mysql_mysqldump" yaml:"mysql_mysqldump"`
	MySQLXtrabackup BackupTool `mapstructure:"mysql_xtrabackup" json:"mysql_xtrabackup" yaml:"mysql_xtrabackup"`
	TidbBr          BackupTool `mapstructure:"tidb_br" json:"tidb_br" yaml:"tidb_br"`
	TidbDumpling    BackupTool `mapstructure:"tidb_dumpling" json:"tidb_dumpling" yaml:"tidb_dumpling"`
	// Redis 备份走 BGSAVE（go-redis 协议触发），不经外部命令，无此处配置。
	// Doris（原生 BACKUP/EXPORT SQL）与 ClickHouse（本期不做）不经工具矩阵。
}

// RestoreTools 恢复工具配置段（阶段 F3 逻辑恢复，对齐 plan.md 10.4 恢复安全）。
// 本期范围裁定：仅支持 MySQL 逻辑恢复（mysql 客户端导入 mysqldump 产物）；
// TiDB（dumpling 产物经 TiDB Lightning 导入）、Redis（RDB 恢复需停库替换
// dump 文件并重启）、物理恢复（xtrabackup --copy-back / br restore 需停库）
// 均属后续演进，执行器与恢复工单创建校验均显式拒绝。
type RestoreTools struct {
	// TimeoutSeconds 单次恢复命令超时（秒），缺省 14400（4h；恢复耗时普遍高于备份）
	TimeoutSeconds int `mapstructure:"timeout_seconds" json:"timeout_seconds" yaml:"timeout_seconds"`
	// MySQLClient mysql 命令行客户端（逻辑恢复导入 mysqldump 产物）。
	// Path 为 binary 绝对路径，Args 为参数模板（占位符 {host} {port} {user}；
	// 备份产物经 stdin 导入且含 USE 语句——mysqldump --databases 产物自带选库，
	// 模板默认不带 {db}（带上而工单未指定库会渲染空串，报 "No database selected"）；
	// 密码经 MYSQL_PWD 环境变量注入）
	MySQLClient BackupTool `mapstructure:"mysql_client" json:"mysql_client" yaml:"mysql_client"`
}

type Notify struct {
	NoticeURL string `mapstructure:"notice_url" json:"notice_url" yaml:"notice_url"`
	Wechat    struct {
		Enable  bool   `mapstructure:"enable" json:"enable" yaml:"enable"`
		Webhook string `mapstructure:"webhook" json:"webhook" yaml:"webhook"`
	}
	Mail struct {
		Enable   bool   `mapstructure:"enable" json:"enable" yaml:"enable"`
		Username string `mapstructure:"username" json:"username" yaml:"username"`
		Password string `mapstructure:"password" json:"password" yaml:"password"`
		Host     string `mapstructure:"host" json:"host" yaml:"host"`
		Port     int    `mapstructure:"port" json:"port" yaml:"port"`
	}
	DingTalk struct {
		Enable   bool   `mapstructure:"enable" json:"enable" yaml:"enable"`
		Webhook  string `mapstructure:"webhook" json:"webhook" yaml:"webhook"`
		Keywords string `mapstructure:"keywords" json:"keywords" yaml:"keywords"`
	}
}

// ProxySQL 配置
type ProxySQL struct {
	User               string `mapstructure:"user" json:"user" yaml:"user"`
	Password           string `mapstructure:"password" json:"password" yaml:"password"`
	DBName             string `mapstructure:"dbname" json:"dbname" yaml:"dbname"`
	ClusterPassword    string `mapstructure:"cluster_password" json:"cluster_password" yaml:"cluster_password"`
	DbaPassword        string `mapstructure:"dba_password" json:"dba_password" yaml:"dba_password"`
	StatsPassword      string `mapstructure:"stats_password" json:"stats_password" yaml:"stats_password"`
	ChickAlicePassword string `mapstructure:"chick_alice_password" json:"chick_alice_password" yaml:"chick_alice_password"`
	MonitorPassword    string `mapstructure:"monitor_password" json:"monitor_password" yaml:"monitor_password"`
	MonitorRPassword   string `mapstructure:"monitor_r_password" json:"monitor_r_password" yaml:"monitor_r_password"`
	MonitorRwPassword  string `mapstructure:"monitor_rw_password" json:"monitor_rw_password" yaml:"monitor_rw_password"`
	MhaPassword        string `mapstructure:"mha_password" json:"mha_password" yaml:"mha_password"`
}

// SlowQueryClickHouse 慢查询 v2 链路的 ClickHouse 只读访问配置
// （clicktail 采集链路，gorods_slowquery 库；本服务仅 SELECT，不建表不写入）。
type SlowQueryClickHouse struct {
	// Host ClickHouse 服务器地址
	Host string `mapstructure:"host" json:"host" yaml:"host"`
	// Port 端口：clickhouse-go/v2 native 协议固定走 9000（区别于 HTTP 8123）
	Port int `mapstructure:"port" json:"port" yaml:"port"`
	// Database 库名（clicktail 采集目标库）
	Database string `mapstructure:"database" json:"database" yaml:"database"`
	// Username 认证用户名
	Username string `mapstructure:"username" json:"username" yaml:"username"`
	// Password 认证密码
	Password string `mapstructure:"password" json:"password" yaml:"password"`
	// TimeoutSeconds 建连与查询统一超时秒数：clickstore 建连超时（<=0 取
	// 默认 5s）；v2 检索查询超时（<=0 取默认 30s，见 api/v2_services.go
	// defaultQueryTimeoutSeconds——FINAL 大聚合的量级评估见该处注释）
	TimeoutSeconds int `mapstructure:"timeout_seconds" json:"timeout_seconds" yaml:"timeout_seconds"`
}

// SlowQuery 慢查询模块配置
type SlowQuery struct {
	// StorageDatabase 慢查询独立存储库名；host/port/凭据复用主 database 配置段
	StorageDatabase string `mapstructure:"storage_database" json:"storage_database" yaml:"storage_database"`
	// ClickHouse 慢查询 v2 链路（clicktail → CH）只读访问配置；
	// 未配置（Host 为空）时 v2 接口返回配置缺失错误，Redis 链路不受影响
	ClickHouse SlowQueryClickHouse `mapstructure:"clickhouse" json:"clickhouse" yaml:"clickhouse"`
}

// InspectionAlertRule 自动巡检告警规则（config.inspection.alert_rules 列表项）。
//
// 匹配语义（对齐参考方案 alerter §7.7）：
//   - Category "*" 匹配全部分类，否则按分类精确匹配；
//   - MinSeverity 有序匹配（info < warning < critical）：规则级别 ≤ finding
//     有效级别即命中（如规则 warning 会命中 warning 与 critical 的 finding）；
//   - Metric 阈值比较（从 ItemResult.Value 提取数值按 operator/threshold
//     比较）本期不实现——字段留白钉住扩展点，命中判定仅用 severity+category。
type InspectionAlertRule struct {
	Category string `mapstructure:"category" json:"category" yaml:"category"`
	// MinSeverity 告警最低级别：critical/warning/info（非法值规则不命中）。
	MinSeverity string `mapstructure:"min_severity" json:"min_severity" yaml:"min_severity"`
	// CooldownMinutes 同一 (规则, 实例) 的告警冷却分钟数；<=0 取默认 30。
	CooldownMinutes int `mapstructure:"cooldown_minutes" json:"cooldown_minutes" yaml:"cooldown_minutes"`
}

// InspectionPrometheus 巡检结果 Prometheus Pushgateway 推送配置。
type InspectionPrometheus struct {
	// PushgatewayURL 推送地址（如 http://pushgateway:9091）；空 = 禁用推送。
	PushgatewayURL string `mapstructure:"pushgateway_url" json:"pushgateway_url" yaml:"pushgateway_url"`
	// JobName pushgateway job 名；空取默认 "db_inspector"。
	JobName string `mapstructure:"job_name" json:"job_name" yaml:"job_name"`
}

// InspectionReportConfig 每日巡检报告配置（GORDS 阶段 E / E4 报告）。
//
// 时序依据：正常巡检凌晨 1 点跑（生产 config.inspection.cron），报告在
// 凌晨 4 点生成——3 小时余量确保汇总到当天已完成的全量巡检结果。
// Enabled 无独立开关：跟随 config.inspection.enabled。
type InspectionReportConfig struct {
	// Cron 报告生成调度表达式（robfig/cron 五段）；空取默认 "0 4 * * *"。
	Cron string `mapstructure:"cron" json:"cron" yaml:"cron"`
}

// Inspection 自动巡检模块配置（GORDS 阶段 E / E4）。
//
// Enabled 默认 false：巡检会主动连接所有受管实例，默认开启会改变现有
// 部署行为，故需在配置中显式 enabled: true 才生效。
type Inspection struct {
	Enabled bool `mapstructure:"enabled" json:"enabled" yaml:"enabled"`
	// Cron 调度表达式（robfig/cron 五段）；空取默认 "0 */12 * * *"。
	Cron string `mapstructure:"cron" json:"cron" yaml:"cron"`
	// AlertRules 告警规则列表；为空时启用一条默认规则（critical 全分类）。
	AlertRules []InspectionAlertRule `mapstructure:"alert_rules" json:"alert_rules" yaml:"alert_rules"`
	Prometheus InspectionPrometheus  `mapstructure:"prometheus" json:"prometheus" yaml:"prometheus"`
	// Report 每日报告生成配置（04:00）；enabled 跟随本段 Enabled。
	Report InspectionReportConfig `mapstructure:"report" json:"report" yaml:"report"`
}

// Alarm 告警中心配置（plan/alarm_platform 告警中心）。
//
// Enabled 默认 false：对账会自动按 (db_type, env) 为新集群创建默认规则
// 绑定（D026），默认开启会改变现有部署行为，需显式启用。
// 注意 ReconcileCron 与 Sync 部分属阶段 3/4，启用告警中心时一并配置。
type Alarm struct {
	Enabled bool `mapstructure:"enabled" json:"enabled" yaml:"enabled"`
	// SyncToken Rule Sync 内部 API 认证令牌（CLI 与 GoRDS 共享，空则拒绝全部同步请求）。
	SyncToken string `mapstructure:"sync_token" json:"sync_token" yaml:"sync_token"`
	// ReconcileCron 对账 Worker 调度表达式（五段）；空取默认每 10 分钟。
	ReconcileCron string `mapstructure:"reconcile_cron" json:"reconcile_cron" yaml:"reconcile_cron"`
}

// Kafka 配置
type Kafka struct {
	Brokers []string `mapstructure:"brokers" json:"brokers" yaml:"brokers"`
	Topic   string   `mapstructure:"topic" json:"topic" yaml:"topic"`
	LogDir  string   `mapstructure:"log_dir" json:"log_dir" yaml:"log_dir"`
}

// Monitor 集群监控配置（Grafana 嵌入跳转）。
type Monitor struct {
	// GrafanaBaseURL Grafana 基础地址（如 http://grafana.example.com:3000）；
	// 空 = 未配置监控，监控接口返回空串（前端显示"未配置监控"）。
	// 拼接方式：{grafana_base_url}/d/mysql-cluster/mysql-cluster?var-cluster={集群名}。
	// Grafana 侧需允许 iframe 嵌入（配置 allow_embedding = true）。
	GrafanaBaseURL string `mapstructure:"grafana_base_url" json:"grafana_base_url" yaml:"grafana_base_url"`
}

// TablesSize 库表数据量每日快照采集配置（GORDS 集群详情页"库表数据量"页签）。
//
// Enabled 默认 false（同 inspection 口径）：采集会主动连接所有受管实例执行
// information_schema 查询，默认开启会改变现有部署行为，需显式 enabled: true。
type TablesSize struct {
	Enabled bool `mapstructure:"enabled" json:"enabled" yaml:"enabled"`
	// Cron 调度表达式（robfig/cron 五段）；空取默认 "0 2 * * *"（每日 2 点）。
	Cron string `mapstructure:"cron" json:"cron" yaml:"cron"`
	// RetentionDays 快照保留天数；<=0 取默认 90，过期快照在每轮采集时顺带删除。
	RetentionDays int `mapstructure:"retention_days" json:"retention_days" yaml:"retention_days"`
	// TimeoutSeconds 单实例建连与 information_schema 查询超时秒数；<=0 取默认 10。
	TimeoutSeconds int `mapstructure:"timeout_seconds" json:"timeout_seconds" yaml:"timeout_seconds"`
}

type Configuration struct {
	App          App          `mapstructure:"app" json:"app" yaml:"app"`
	Crontab      Crontab      `mapstructure:"crontab" json:"crontab" yaml:"crontab"`
	Log          Log          `mapstructure:"log" json:"log" yaml:"log"`
	Database     Database     `mapstructure:"database" json:"database" yaml:"database"`
	Redis        Redis        `mapstructure:"redis" json:"redis" yaml:"redis"`
	Das          Das          `mapstructure:"das" json:"das" yaml:"das"`
	Ghost        Ghost        `mapstructure:"ghost" json:"ghost" yaml:"ghost"`
	BackupTools  BackupTools  `mapstructure:"backup_tools" json:"backup_tools" yaml:"backup_tools"`
	RestoreTools RestoreTools `mapstructure:"restore_tools" json:"restore_tools" yaml:"restore_tools"`
	Notify       Notify       `mapstructure:"-" json:"notify" yaml:"-"`
	ProxySQL     ProxySQL     `mapstructure:"proxysql" json:"proxysql" yaml:"proxysql"`
	Kafka        Kafka        `mapstructure:"kafka" json:"kafka" yaml:"kafka"`
	SlowQuery    SlowQuery    `mapstructure:"slowquery" json:"slowquery" yaml:"slowquery"`
	Inspection   Inspection   `mapstructure:"inspection" json:"inspection" yaml:"inspection"`
	Alarm        Alarm        `mapstructure:"alarm" json:"alarm" yaml:"alarm"`
	Monitor      Monitor      `mapstructure:"monitor" json:"monitor" yaml:"monitor"`
	TablesSize   TablesSize   `mapstructure:"tables_size" json:"tables_size" yaml:"tables_size"`
}
