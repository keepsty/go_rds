// Package clickhouse 实现 ClickHouse 工单执行器（DML/DDL/EXPORT）。
//
// 写执行能力由 internal/database/clickhouse 适配器提供（Executor 扩展契约，
// 不进 Capabilities 能力声明，das 只读边界不变），本包通过接口断言使用。
// 与 tidb/mysql 执行器（database/sql 直连）不同，CH 执行统一走适配层：
// 每次 Execute/Query 独立建连、用后即关。
//
// ClickHouse 特有语义：
//   - ALTER TABLE ... DELETE/UPDATE/MATERIALIZE（及 DROP/DETACH PARTITION）实质是
//     异步 mutation：提交即返回，后台执行，状态记录在 system.mutations——执行后
//     轮询跟踪（见 mutation.go）；
//   - mutation 不可逆，不生成回滚 SQL（ReturnData.RollbackSQL 恒为空）；
//   - 驱动 Exec 不返回影响行数，AffectedRows 恒为 0。
package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/database"
	dbclickhouse "github.com/keepsty/go_rds/internal/database/clickhouse"
	"github.com/keepsty/go_rds/internal/orders/api/base"
	"github.com/keepsty/go_rds/pkg/utils"
)

// toConnectionConfig base.DBConfig → 适配层 ConnectionConfig。
// 工单链路无语句级超时配置（与 tidb/mysql 执行器一致，不设 Timeout）。
func toConnectionConfig(cfg *base.DBConfig) database.ConnectionConfig {
	return database.ConnectionConfig{
		Host:     cfg.Hostname,
		Port:     int(cfg.Port),
		User:     cfg.UserName,
		Password: cfg.Password,
		Schema:   cfg.Schema,
	}
}

// newExecutors 构造适配器并通过接口断言取得写执行能力：
// 第一个返回值为 Executor（Execute 写执行），第二个为 SQLAdapter
// （mutation 跟踪查询与导出 SELECT 走 Query 只读路径）。
func newExecutors() (dbclickhouse.Executor, database.SQLAdapter, error) {
	a := dbclickhouse.New()
	exec, ok := a.(dbclickhouse.Executor)
	if !ok {
		return nil, nil, errors.New("clickhouse 适配器未实现写执行能力")
	}
	return exec, a, nil
}

// runClickHouseSQL DML/DDL 公共执行体：
// Ping → Execute 提交 →（mutation 类）轮询 system.mutations 跟踪 → 日志推送。
// 执行日志经 base.ExecuteLogger/RedisPublisher 推送（对齐 tidb/mysql 模式）。
func runClickHouseSQL(cfg *base.DBConfig) (data base.ReturnData, err error) {
	logger := base.NewExecuteLogger()
	publisher := base.NewRedisPublisher()

	log := func(msg string) {
		cleaned := strings.TrimSpace(msg)
		formatted := logger.Add(cleaned) + "\n"
		publisher.Publish(cfg.OrderID, cfg.TaskID, utils.RenderLogStream, formatted)
	}

	exec, qa, err := newExecutors()
	if err != nil {
		log(err.Error())
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}

	connCfg := toConnectionConfig(cfg)
	ctx := context.Background()

	// 探活（适配器无状态，Ping 仅用于访问性检查与日志）
	if err := qa.Ping(ctx, connCfg); err != nil {
		log(fmt.Sprintf("访问数据库(%s:%d)失败，错误：%s", cfg.Hostname, cfg.Port, err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("访问数据库(%s:%d)成功", cfg.Hostname, cfg.Port))

	startTime := time.Now()

	// 提交 SQL（mutation 类语句在适配层以 mutations_sync=0 强制异步提交，不等待）
	res, err := exec.Execute(ctx, connCfg, database.QueryRequest{
		SQL:    cfg.SQL,
		Schema: cfg.Schema,
	})
	if err != nil {
		log(fmt.Sprintf("SQL执行失败，错误：%s", err.Error()))
		data.ExecuteLog = logger.String()
		return data, base.SQLExecuteError{Err: err}
	}
	log(fmt.Sprintf("SQL执行成功（已提交），执行耗时：%s",
		utils.HumanfriendlyTimeUnit(time.Since(startTime))))

	// ClickHouse 不返回影响行数
	data.AffectedRows = 0
	log("ClickHouse 执行不返回影响行数")

	// mutation 类语句：提交后异步执行，轮询 system.mutations 跟踪完成状态。
	// 已知边界：轻量删除 `DELETE FROM t WHERE ...`（CH 22.8+，底层同为异步
	// mutation）未纳入 IsMutationSQL 识别，此处按同步语句处理、不做跟踪。
	if dbclickhouse.IsMutationSQL(cfg.SQL) {
		if res.QueryID != "" {
			log(fmt.Sprintf("已提交 mutation，mutation_id：%s", res.QueryID))
		} else {
			log("未获取到 mutation_id，将按表跟踪未完成 mutation")
		}

		tracker := newMutationTracker(ctx, qa, connCfg, cfg.OrderID, cfg.TaskID, log)
		track := tracker.track(cfg.SQL, cfg.Schema, res.QueryID)
		data.ExecuteCostTime = utils.HumanfriendlyTimeUnit(time.Since(startTime))
		data.ExecuteLog = logger.String()

		switch {
		case track.FailReason != "":
			log(fmt.Sprintf("mutation 执行失败：%s", track.FailReason))
			return data, base.SQLExecuteError{
				Err: fmt.Errorf("mutation 执行失败：%s", track.FailReason),
			}
		case !track.Done:
			// 超时未确认（或未能定位 mutation）：本层不猜测结果，返回明确
			// "状态待确认"错误，由上层标记，需人工核查 system.mutations
			log("mutation 未在超时时间内确认完成")
			return data, base.SQLExecuteError{Err: &MutationPendingError{
				Reason: fmt.Sprintf("已提交但未在 %s 内确认完成，请人工核查 system.mutations（table：%s）",
					utils.HumanfriendlyTimeUnit(mutationTrackTimeout), mutationTargetDesc(cfg.SQL, cfg.Schema)),
			}}
		}
		log("mutation 执行完成")
	}

	// ClickHouse mutation/DDL 不可逆：不生成回滚 SQL，RollbackSQL 恒为空
	log("ClickHouse mutation 不可逆，不生成回滚SQL")

	data.ExecuteCostTime = utils.HumanfriendlyTimeUnit(time.Since(startTime))
	data.ExecuteLog = logger.String()
	return
}

// mutationTargetDesc 提取 mutation 目标库表描述（用于待确认错误信息），
// 解析失败时回退 "unknown"。
func mutationTargetDesc(sql, schema string) string {
	db, table, ok := dbclickhouse.ExtractAlterTable(sql)
	if !ok || table == "" {
		return "unknown"
	}
	if db == "" {
		db = schema
	}
	return fmt.Sprintf("%s.%s", db, table)
}
