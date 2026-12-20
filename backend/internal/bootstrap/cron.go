package bootstrap

import (
	"strings"
	"time"

	"github.com/keepsty/go_rds/internal/global"

	commonTasks "github.com/keepsty/go_rds/internal/common/tasks"
	dasTasks "github.com/keepsty/go_rds/internal/das/tasks"
	inspectionAPI "github.com/keepsty/go_rds/internal/inspection/api"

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
