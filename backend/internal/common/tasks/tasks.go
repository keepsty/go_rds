package tasks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/doris"
	"github.com/keepsty/go_rds/internal/database/redis"
	"github.com/keepsty/go_rds/internal/global"

	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/keepsty/go_rds/internal/common/models"
	"github.com/keepsty/go_rds/internal/das/dao"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// 忽略下面的库
var ignoredSchemas []string = []string{
	"'PERFORMANCE_SCHEMA'",
	"'INFORMATION_SCHEMA'",
	"'performance_schema'",
	"'information_schema'",
	"'MYSQL'",
	"'mysql'",
}

// 空库将不会被同步 && 不采集ghost表
var mysqlQuery string = fmt.Sprintf(`
	SELECT 
		SCHEMA_NAME AS TABLE_SCHEMA
	FROM 
		INFORMATION_SCHEMA.SCHEMATA
	WHERE 
		SCHEMA_NAME NOT IN (%s)
	`, strings.Join(ignoredSchemas, ","))

var clickhouseQuery string = fmt.Sprintf(`
	SELECT 
		name AS TABLE_SCHEMA
	FROM 
		system.databases
	WHERE 
		name NOT IN (%s)
`, strings.Join(ignoredSchemas, ","))

// 元数据同步使用的适配器工厂（B8 新增分支：Doris 走统一适配层 SQLAdapter.Query，
// Redis 走 KVAdapter.ExecuteCommand）。
//
// 说明：统一适配层的全局注册方式尚未落定——统一 Registry 的接入（das 的
// getRegistry 模式与全局注册中心打通）属 Wave 后期工作；为避免在本任务中
// 触碰 das 与 bootstrap，这里局部构造适配器实例（适配器本身无状态，每次
// 调用独立建连、用后即关）。Wave 后期统一时，将此处工厂替换为
// database.Registry.Get(type) 即可。
//
// 工厂以包级变量形式存在，便于测试注入 fake 适配器（见 tasks_test.go）。
var (
	newDorisAdapter = func() database.SQLAdapter { return doris.New() }
	newRedisAdapter = func() database.KVAdapter { return redis.New() }
)

// 插入schema数据
func CreateSchemaRecord(instanceID uuid.UUID, row map[string]interface{}) {
	// 如果记录不存在，插入
	var schemas models.InsightInstanceSchemas
	result := global.App.DB.Table("insight_instance_schemas").Where("`instance_id`=? and `schema`=?", instanceID, row["TABLE_SCHEMA"]).First(&schemas)
	if result.Error != nil {
		if result.Error == gorm.ErrRecordNotFound {
			schemaVal, ok := row["TABLE_SCHEMA"].(string)
			if !ok {
				return
			}
			schema := models.InsightInstanceSchemas{InstanceID: instanceID, Schema: schemaVal}
			global.App.DB.Create(&schema)
		}
	} else {
		// 如果schema删除后又被新建，更新is_deleted状态
		global.App.DB.Model(&models.InsightInstanceSchemas{}).Where("instance_id = ? and `schema`=?", instanceID, row["TABLE_SCHEMA"]).Update(`IsDeleted`, false)
	}
}

// 将schema记录更新为软删除
func UpdateSchemaRecordAsSoftDel(instanceID uuid.UUID, schema string) {
	// 将指定的schema更新为软删除
	global.App.DB.Model(&models.InsightInstanceSchemas{}).Where("instance_id=? and `schema`=?", instanceID, schema).Update(`IsDeleted`, true)
}

// 检查源schema是否被删除
func CheckSourceSchemasIsDeleted(instanceID uuid.UUID, data *[]map[string]interface{}) {
	// 获取源schemas
	var sourceSchemas []string
	for _, row := range *data {
		schemaVal, ok := row["TABLE_SCHEMA"].(string)
		if !ok {
			continue
		}
		sourceSchemas = append(sourceSchemas, schemaVal)
	}
	// 从库里读取指定cid的schemas
	type Result struct {
		Schema string
	}
	var result []Result
	var localSchemas []string
	global.App.DB.Table("insight_instance_schemas").Where("`instance_id`=?", instanceID).Scan(&result)
	for _, i := range result {
		localSchemas = append(localSchemas, i.Schema)
	}
	// 找出源已经删除的schema
	for _, l := range localSchemas {
		if !utils.IsContain(sourceSchemas, l) {
			UpdateSchemaRecordAsSoftDel(instanceID, l)
		}
	}
}

// connTimeout 单实例元数据查询超时，与原 SyncDBMeta 内联实现的 10s 保持一致。
const connTimeout = 10 * time.Second

// fetchSchemaData 根据实例 db_type 从源实例获取库列表行集。
//
// 返回值约定：err != nil 表示查询失败；data == nil 且 err == nil 表示该
// 类型无需同步 schema（如 Redis 跳过）或类型不支持——调用方应直接返回。
func fetchSchemaData(ctx context.Context, row models.InsightInstances, plainPassword string) (*[]map[string]any, error) {
	switch strings.ToLower(string(row.DbType)) {
	case "mysql", "tidb":
		db := dao.DB{
			User:     row.User,
			Password: plainPassword,
			Host:     row.Hostname,
			Port:     row.Port,
			Params:   map[string]string{"group_concat_max_len": "67108864"},
			Ctx:      ctx,
		}
		_, data, err := db.Query(mysqlQuery)
		return data, err
	case "clickhouse":
		db := dao.ClickhouseDB{
			User:     row.User,
			Password: plainPassword,
			Host:     row.Hostname,
			Port:     row.Port,
			Ctx:      ctx,
		}
		_, data, err := db.Query(clickhouseQuery)
		return data, err
	case "doris":
		// Doris FE 兼容 MySQL 协议，schema 查询与 mysql/tidb 分支同构：
		// 复用 mysqlQuery 查 information_schema.schemata，经统一适配层
		// （SQLAdapter.Query）执行。密码为解密后的明文，仅内存传递。
		adapter := newDorisAdapter()
		cfg := database.ConnectionConfig{
			Host:     row.Hostname,
			Port:     row.Port,
			User:     row.User,
			Password: plainPassword,
			Timeout:  connTimeout,
		}
		result, err := adapter.Query(ctx, cfg, database.QueryRequest{SQL: mysqlQuery})
		if err != nil {
			return nil, err
		}
		return queryResultToSchemaRows(result), nil
	case "redis":
		// Redis 无 schema 概念：跳过 schema 同步，不报错。
		// 经 KVAdapter 执行 DBSIZE 作连通性与规模观测（best-effort，
		// 失败不影响跳过逻辑，也不视为同步失败）。
		kv := newRedisAdapter()
		cfg := database.ConnectionConfig{
			Host:     row.Hostname,
			Port:     row.Port,
			User:     row.User,
			Password: plainPassword,
			Timeout:  connTimeout,
		}
		keyCount := "未知（DBSIZE 执行失败）"
		result, err := kv.ExecuteCommand(ctx, cfg, []string{"DBSIZE"}, database.KVOptions{})
		if err == nil && len(result.Rows) > 0 && len(result.Rows[0]) > 0 {
			keyCount = fmt.Sprintf("%v", result.Rows[0][0])
		}
		global.App.Log.Info(fmt.Sprintf("Redis实例%s:%d无schema概念，跳过schema同步（DBSIZE=%s）", row.Hostname, row.Port, keyCount))
		return nil, nil
	default:
		global.App.Log.Warn(fmt.Sprintf("不支持的数据库类型：%s", row.DbType))
		return nil, nil
	}
}

// queryResultToSchemaRows 将统一适配层的 QueryResult 转换为
// CreateSchemaRecord/CheckSourceSchemasIsDeleted 消费的行结构
// （row["TABLE_SCHEMA"]）。仅保留 TABLE_SCHEMA 列，NULL 与非字符串值
// 跳过；缺少该列时返回空行集。
func queryResultToSchemaRows(result database.QueryResult) *[]map[string]any {
	colIdx := -1
	for i, col := range result.Columns {
		if col == "TABLE_SCHEMA" {
			colIdx = i
			break
		}
	}
	rows := make([]map[string]any, 0, len(result.Rows))
	if colIdx < 0 {
		return &rows
	}
	for _, r := range result.Rows {
		if colIdx >= len(r) {
			continue
		}
		if val, ok := r[colIdx].(string); ok {
			rows = append(rows, map[string]any{"TABLE_SCHEMA": val})
		}
	}
	return &rows
}

// 从用户定义的远程数据库实例同步库信息
func SyncDBMeta() {
	// 获取数据库配置列表
	var records []models.InsightInstances
	global.App.DB.Table("insight_instances").Scan(&records)
	// 启动4个并发
	var wg sync.WaitGroup
	ch := make(chan struct{}, 4)
	for _, row := range records {
		ch <- struct{}{}
		wg.Add(1)
		// 获取目标数据库的库信息
		go func(row models.InsightInstances) {
			defer func() {
				<-ch
				wg.Done()
			}()

			// 执行SQL超时
			ctx, cancel := context.WithTimeout(context.Background(), connTimeout)
			defer cancel()

			// 解密密码
			plainPassword, err := utils.Decrypt(row.Password)
			if err != nil {
				global.App.Log.Error(fmt.Sprintf("从主机%s:%d同步元数据失败，密码解密失败，错误信息：%s", row.Hostname, row.Port, err.Error()))
				return
			}

			data, err := fetchSchemaData(ctx, row, plainPassword)
			if err != nil {
				global.App.Log.Error(fmt.Sprintf("从主机%s:%d同步元数据失败，错误信息：%s", row.Hostname, row.Port, err.Error()))
				return
			}
			if data == nil {
				// 该类型无需同步 schema（如 Redis 跳过）或类型不支持，
				// fetchSchemaData 内已记录相应日志
				return
			}
			if len(*data) == 0 {
				global.App.Log.Warn(fmt.Sprintf("从主机%s:%d同步元数据失败，未发现库记录，请检查账号%s是否有SELECT权限", row.Hostname, row.Port, row.User))
			}
			// 创建元数据记录
			for _, d := range *data {
				global.App.Log.Debug(fmt.Sprintf("从主机%s:%d同步元数据成功，主机实例ID：%s 库：%s", row.Hostname, row.Port, row.InstanceID.String(), d["TABLE_SCHEMA"]))
				CreateSchemaRecord(row.InstanceID, d)
			}
			// 判断源库是否被删除
			CheckSourceSchemasIsDeleted(row.InstanceID, data)
		}(row)
	}
	wg.Wait()
}
