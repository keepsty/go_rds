/*
@Desc    :   检查TiDB异常的连接是否被释放，如果没有，触发kill操作。
			 原因是TiDB不支持DB接口上下文超时自动结束会话
			 已测试不支持版本：TiDB5.x/TiDB6.x
*/

package tasks

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/pkg/utils"

	"github.com/keepsty/go_rds/internal/das/models"
	"github.com/keepsty/go_rds/internal/database"
	"github.com/keepsty/go_rds/internal/database/tidb"
)

// killTiDBRegistry tasks 模块专用 Registry；包内懒初始化（sync.Once），
// 与 das services 的适配层接入方式一致，不依赖 bootstrap/app 注册。
var (
	killTiDBRegistryOnce sync.Once
	killTiDBRegistry     *database.Registry
)

func getKillTiDBRegistry() *database.Registry {
	killTiDBRegistryOnce.Do(func() {
		killTiDBRegistry = database.NewRegistry()
		killTiDBRegistry.Register(tidb.New())
	})
	return killTiDBRegistry
}

// killTiDBAdapter 取 TiDB SQL 适配器（能力校验 CapSQLQuery）。
func killTiDBAdapter() (database.SQLAdapter, error) {
	if err := getKillTiDBRegistry().RequireCapability(database.TypeTiDB, database.CapSQLQuery); err != nil {
		return nil, fmt.Errorf("TiDB 适配器暂不支持查询能力: %w", err)
	}
	a, err := getKillTiDBRegistry().Get(database.TypeTiDB)
	if err != nil {
		return nil, fmt.Errorf("TiDB 适配器未注册: %w", err)
	}
	sqlAdapter, ok := a.(database.SQLAdapter)
	if !ok {
		return nil, fmt.Errorf("TiDB 适配器未实现 SQLAdapter")
	}
	return sqlAdapter, nil
}

// killTiDBConnCfg 由查询记录构造连接配置；schema 固定 information_schema
// （对齐原 dao.DB.Database），拨号超时对齐原 dao.DB.Open 固定 3s。
func killTiDBConnCfg(row tidbQueryRecord, plainPassword string) database.ConnectionConfig {
	return database.ConnectionConfig{
		Host:     row.Hostname,
		Port:     row.Port,
		User:     row.User,
		Password: plainPassword,
		Schema:   "information_schema",
		Timeout:  3 * time.Second,
	}
}

type tidbQueryRecord struct {
	Username  string
	RequestID string
	Hostname  string
	Port      int
	User      string
	Password  string
}

type KillTiDBQuery struct{}

func (k *KillTiDBQuery) getDASRecords() *[]tidbQueryRecord {
	// 获取global.App.Config.Config.MaxExecutionTime/1000时间内tidb异常的查询记录
	var results []tidbQueryRecord
	global.App.DB.Model(&models.InsightDASRecords{}).
		Select("insight_das_records.username, insight_das_records.request_id, insight_instances.hostname, insight_instances.port").
		Joins("join insight_instances on insight_das_records.instance_id = insight_instances.instance_id").
		Where("insight_das_records.is_finish=1 and insight_das_records.is_kill=0").
		Where("insight_das_records.created_at>= date_sub(now(), interval ? second)", global.App.Config.Das.MaxExecutionTime/1000).
		Where("insight_instances.db_type = 'TiDB'").
		Scan(&results)
	return &results
}

func (k *KillTiDBQuery) match(row tidbQueryRecord) (*[]string, *[]map[string]interface{}, error) {
	// 根据RequestID和查询时请求用户获取异常查询的信息
	query := fmt.Sprintf(
		`
		select 
			*
		from 
			information_schema.processlist 
		where 
			User="%s" 
			and DB!="information_schema"
			and INFO like "%%%s%%"
	`, row.User, row.RequestID)
	ctx, cancel := context.WithTimeout(context.Background(), 3000*time.Millisecond)
	defer cancel()

	plainPassword, err := utils.Decrypt(row.Password)
	if err != nil {
		return nil, nil, err
	}
	adapter, err := killTiDBAdapter()
	if err != nil {
		return nil, nil, err
	}
	// 语句级超时对齐原 3s ctx deadline（覆盖建连与查询全过程）
	req := database.QueryRequest{SQL: query, Timeout: 3 * time.Second}
	res, err := adapter.Query(ctx, killTiDBConnCfg(row, plainPassword), req)
	if err != nil {
		return nil, nil, err
	}
	columns, data := queryResultToMaps(res)
	return columns, data, nil
}

// queryResultToMaps 将适配层结果转换为原 dao.DB.Query 的行 map 形式。
// information_schema.processlist 列名唯一，无需重复列名重命名。
func queryResultToMaps(res database.QueryResult) (*[]string, *[]map[string]interface{}) {
	columns := res.Columns
	rows := make([]map[string]interface{}, 0, len(res.Rows))
	for _, row := range res.Rows {
		m := make(map[string]interface{}, len(columns))
		for i, v := range row {
			m[columns[i]] = v
		}
		rows = append(rows, m)
	}
	return &columns, &rows
}

func (k *KillTiDBQuery) update(request_id string) {
	// 更新记录
	global.App.DB.Model(&models.InsightDASRecords{}).Where("request_id=?", request_id).Update("is_kill", true)
}

func (k *KillTiDBQuery) kill(row tidbQueryRecord) {
	_, data, err := k.match(row)
	if err != nil {
		return
	}
	plainPassword, err := utils.Decrypt(row.Password)
	if err != nil {
		return
	}
	adapter, err := killTiDBAdapter()
	if err != nil {
		return
	}
	for _, d := range *data {
		killUser, ok := d["USER"].(string)
		if !ok {
			continue
		}
		if killUser == row.User {
			idStr, ok := d["ID"].(string)
			if !ok {
				continue
			}
			queryID, _ := strconv.Atoi(idStr)
			query := fmt.Sprintf("kill tidb query %d", queryID)
			// KILL 语句走适配器执行路径（resultless → ExecContext），
			// 语句级超时对齐原 3s ctx deadline
			ctx, cancel := context.WithTimeout(context.Background(), 3000*time.Millisecond)
			_, err := adapter.Query(ctx, killTiDBConnCfg(row, plainPassword),
				database.QueryRequest{SQL: query, Timeout: 3 * time.Second})
			cancel()
			if err != nil {
				global.App.Log.Errorf("`kill tidb query %d` Faild, RequestID: %s, Error:%s", queryID, row.RequestID, err.Error())
			} else {
				global.App.Log.Infof("`kill tidb query %d` Success, RequestID: %s,", queryID, row.RequestID)
				k.update(row.RequestID)
			}
		}
	}
}

func (k *KillTiDBQuery) Run() {
	// 开启5个并发
	var wg sync.WaitGroup
	ch := make(chan struct{}, 5)
	for _, i := range *k.getDASRecords() {
		ch <- struct{}{}
		wg.Add(1)
		go func(i tidbQueryRecord) {
			defer wg.Done()
			k.kill(i)
			<-ch
		}(i)
	}
	wg.Wait()
}
