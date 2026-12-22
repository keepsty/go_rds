package bootstrap

import (
	"context"
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/global"

	commonTasks "github.com/keepsty/go_rds/internal/common/tasks"
	dasTasks "github.com/keepsty/go_rds/internal/das/tasks"
	inspectionAPI "github.com/keepsty/go_rds/internal/inspection/api"
	inspectionReport "github.com/keepsty/go_rds/internal/inspection/report"

	alarmServices "github.com/keepsty/go_rds/internal/alarm/services"
	clusterServices "github.com/keepsty/go_rds/internal/cluster/services"

	"github.com/robfig/cron/v3"
)

func InitializeCron() {
	global.App.Cron = cron.New()

	go func() {
		_, err := global.App.Cron.AddFunc(global.App.Config.Crontab.SyncDBMetas, func() {
			global.App.Log.Info("Run SyncDBMeta At:", time.Now())
			commonTasks.SyncDBMeta()
		})
		if err != nil {
			global.App.Log.Error(err)
		}

		_, err = global.App.Cron.AddFunc("*/5 * * * *", func() {
			global.App.Log.Info("Run KillTiDBQuery At:", time.Now())
			kill := dasTasks.KillTiDBQuery{}
			kill.Run()
		})
		if err != nil {
			global.App.Log.Error(err)
		}

		registerInspectionCron()
		registerInspectionReportCron()
		registerTablesSizeCron()
		registerAlarmReconcileCron()
		registerAlarmSilenceScheduler()
		registerAlarmNotifyWorker()
		global.App.Cron.Start()
	}()
}

// registerInspectionCron 注册自动巡检调度任务（GORDS 阶段 E / E4a）。
//
// 调度形态：不做 per-instance job（实例级注册/重建过重）——单任务遍历
// 全部启用实例，轮内互斥/有界并发/失败退避由 inspection/api.RunInspectionRound
// 内部承担（Redis SetNX 锁 + 有界并发 2，参考方案 redis_slowlog 模式）。
//
// 开关语义：config.inspection.enabled=false（默认 false，需显式启用——
// 巡检会主动连接所有受管实例，默认开启会改变现有部署行为）时整体关闭，
// 不注册任务。
func registerInspectionCron() {
	cfg := global.App.Config.Inspection
	if !cfg.Enabled {
		global.App.Log.Info("inspection disabled, skip cron registration")
		return
	}

	spec := strings.TrimSpace(cfg.Cron)
	if spec == "" {
		spec = inspectionAPI.DefaultCron
	}

	_, err := global.App.Cron.AddFunc(spec, func() {
		global.App.Log.Info("Run InspectionRound At:", time.Now())
		inspectionAPI.RunInspectionRound()
	})
	if err != nil {
		global.App.Log.Error("register inspection cron failed:", err)
		return
	}
	global.App.Log.Info("inspection cron registered:", spec)
}

// registerInspectionReportCron 注册每日巡检报告生成任务（GORDS 阶段 E / E4
// 报告，最小追加）。
//
// 开关语义：enabled 跟随 config.inspection.enabled（报告是巡检产出的下游
// 消费端，巡检关闭时无数据可汇总，不单独设开关）。
//
// 时序依据（注释钉住，改动 cron 默认值时需复核）：正常巡检凌晨 1 点跑
// （生产 config.inspection.cron），报告在凌晨 4 点生成
// （config.inspection.report.cron，默认 report.DefaultCron = "0 4 * * *"）
// ——3 小时余量确保汇总到"started_at 落在 date 当天"的已完成全量巡检结果；
// 生成任务为幂等 UPSERT（同日重跑覆盖），启动后首次触发也可补当天报告。
func registerInspectionReportCron() {
	cfg := global.App.Config.Inspection
	if !cfg.Enabled {
		return // 跟随巡检开关（巡检关闭时已输出 skip 日志，此处静默）
	}

	spec := strings.TrimSpace(cfg.Report.Cron)
	if spec == "" {
		spec = inspectionReport.DefaultCron
	}

	_, err := global.App.Cron.AddFunc(spec, func() {
		global.App.Log.Info("Run InspectionReport At:", time.Now())
		if _, err := inspectionReport.GenerateDailyReport(context.Background(),
			global.App.DB, time.Now()); err != nil {
			global.App.Log.Error("generate inspection report failed:", err)
		}
	})
	if err != nil {
		global.App.Log.Error("register inspection report cron failed:", err)
		return
	}
	global.App.Log.Info("inspection report cron registered:", spec)
}

// registerTablesSizeCron 注册库表数据量每日快照采集调度任务（GORDS 集群详情
// CD1）。调度形态对齐巡检：单任务遍历全部状态正常实例，轮内互斥（Redis
// SetNX）/有界并发/单实例超时由 cluster services.runTablesSizeRound 承担。
//
// 开关语义：config.tables_size.enabled=false（默认 false，需显式启用——采集
// 会主动连接所有受管实例）时不注册任务；cron 空/非法取默认每日 2 点。
func registerTablesSizeCron() {
	cfg := global.App.Config.TablesSize
	if !cfg.Enabled {
		global.App.Log.Info("tables_size disabled, skip cron registration")
		return
	}

	spec := strings.TrimSpace(cfg.Cron)
	if spec == "" {
		spec = clusterServices.TablesSizeDefaultCron
	}

	_, err := global.App.Cron.AddFunc(spec, func() {
		global.App.Log.Info("Run TablesSizeCollection At:", time.Now())
		clusterServices.RunTablesSizeCollection()
	})
	if err != nil {
		global.App.Log.Error("register tables_size cron failed:", err)
		return
	}
	global.App.Log.Info("tables_size cron registered:", spec)
}

// registerAlarmReconcileCron 注册告警中心对账 Worker 调度任务（plan/alarm_platform
// 3 号文档 / 基线 D026、D027）。
//
// 职责：默认绑定补齐（新集群按 db_type+env 自动绑定启用模板）、实例规则
// 幂等补齐、兜底删除保护（二次确认 + 30 分钟保护期）。显式删除集群走
// cluster services.DeleteCluster 的事务级联，不经本任务。
//
// 开关语义：config.alarm.enabled=false（默认 false，需显式启用——对账会
// 为新集群自动创建默认绑定，默认开启会改变现有部署行为）时整体关闭。
// 单实例互斥：对账操作全部幂等，多实例并发重复执行无副作用，一期不引
// 入额外分布式锁（与巡检 SetNX 模式不同：本任务只做数据库内一致性维护）。
func registerAlarmReconcileCron() {
	cfg := global.App.Config.Alarm
	if !cfg.Enabled {
		global.App.Log.Info("alarm reconcile disabled, skip cron registration")
		return
	}

	spec := strings.TrimSpace(cfg.ReconcileCron)
	if spec == "" {
		spec = alarmServices.ReconcileDefaultCron
	}

	_, err := global.App.Cron.AddFunc(spec, func() {
		global.App.Log.Info("Run AlarmReconcile At:", time.Now())
		alarmServices.RunReconcile()
	})
	if err != nil {
		global.App.Log.Error("register alarm reconcile cron failed:", err)
		return
	}
	global.App.Log.Info("alarm reconcile cron registered:", spec)
}

// registerAlarmSilenceScheduler 注册静默状态派生任务（5 号文档 6.2）。
// 每分钟翻转 PENDING→ACTIVE / ACTIVE→EXPIRED；status 仅展示与统计用途，
// 静默命中判断只看时间窗口与解除状态（4.1），本任务延迟不影响正确性。
// 开关跟随 config.alarm.enabled。
func registerAlarmSilenceScheduler() {
	cfg := global.App.Config.Alarm
	if !cfg.Enabled {
		return
	}
	_, err := global.App.Cron.AddFunc("* * * * *", func() {
		alarmServices.RunSilenceScheduler()
	})
	if err != nil {
		global.App.Log.Error("register alarm silence scheduler failed:", err)
		return
	}
	global.App.Log.Info("alarm silence scheduler registered: * * * * *")
}

// registerAlarmNotifyWorker 注册告警通知 Worker（4 号文档 §7）。
// 每分钟扫描待发送任务：静默判断 → 冷却判断 → 发送 → 状态更新/退避重试。
// 多实例并发由任务领取条件更新（PENDING/FAILED→SENDING）互斥。
// 开关跟随 config.alarm.enabled。
func registerAlarmNotifyWorker() {
	cfg := global.App.Config.Alarm
	if !cfg.Enabled {
		return
	}
	_, err := global.App.Cron.AddFunc("* * * * *", func() {
		alarmServices.RunNotifyWorker()
	})
	if err != nil {
		global.App.Log.Error("register alarm notify worker failed:", err)
		return
	}
	global.App.Log.Info("alarm notify worker registered: * * * * *")
}
