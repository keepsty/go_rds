// rule-sync 命令：GoRDS 告警中心 Prometheus 规则同步 CLI（独立进程，plan/alarm_platform 3 号文档 §6）
//
// 运行方式：
//
//	rule-sync -config rule-sync.yaml            # 常驻，按 interval 周期同步
//	rule-sync -config rule-sync.yaml -once      # 单次执行后退出（人工触发/调试）
//
// 行为：遍历配置的全部 target，逐个拉取有效规则、对比 desired_hash 与
// 本地 applied_hash，变化时 promtool 校验 + 原子发布 + reload + 加载校验，
// 成功后回写 GoRDS（applied_hash 仅成功时更新）。发布失败自动恢复上一份
// 成功配置。同一 target 串行执行（单进程内逐个处理），多实例部署需自行
// 保证同一 target 只有一个 CLI 实例负责（3 号文档 9.1）。
package main

import (
	"flag"
	"log"
	"time"

	alarmCLI "github.com/keepsty/go_rds/internal/alarm/cli"
)

func main() {
	configPath := flag.String("config", "rule-sync.yaml", "配置文件路径")
	once := flag.Bool("once", false, "单次执行后退出")
	flag.Parse()

	cfg, err := alarmCLI.LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	interval := 10 * time.Minute
	if cfg.Sync.Interval != "" {
		if d, perr := time.ParseDuration(cfg.Sync.Interval); perr == nil && d > 0 {
			interval = d
		}
	}

	for {
		for i := range cfg.Targets {
			t := &cfg.Targets[i]
			published, err := alarmCLI.RunTarget(cfg, t)
			if err != nil {
				log.Printf("[%s] 同步失败: %v", t.ID, err)
				continue
			}
			if published {
				log.Printf("[%s] 规则已发布", t.ID)
			} else {
				log.Printf("[%s] 无变化", t.ID)
			}
		}
		if *once {
			return
		}
		time.Sleep(interval)
	}
}
