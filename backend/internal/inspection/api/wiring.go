// 生产环境接线（global.App 访问与告警通知渠道）。独立文件使 runner.go
// 的核心逻辑保持零 global 依赖（离线测试友好）。
package api

import (
	"context"
	"fmt"
	"time"

	"github.com/keepsty/go_rds/internal/config"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/internal/inspection/alert"
	"github.com/keepsty/go_rds/pkg/notifier"

	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// redisRoundLock go-redis 客户端到 RoundLock seam 的适配（Client 方法
// 返回 *BoolCmd/*IntCmd，不直接满足 (bool, error)/(error) 接口签名）。
type redisRoundLock struct {
	client *redis.Client
}

func (l redisRoundLock) SetNX(ctx context.Context, key string, value interface{}, expiration time.Duration) (bool, error) {
	return l.client.SetNX(ctx, key, value, expiration).Result()
}

func (l redisRoundLock) Del(ctx context.Context, keys ...string) error {
	_, err := l.client.Del(ctx, keys...).Result()
	return err
}

// globalAppConfig 读取 config.inspection 配置段。
func globalAppConfig() config.Inspection {
	return global.App.Config.Inspection
}

// globalDB 平台库连接。
func globalDB() *gorm.DB { return global.App.DB }

// globalRedis 轮询互斥锁（go-redis 客户端的 RoundLock 适配；可能为 nil：
// config.redis.host 为空时 InitializeRedis 返回 nil，轮询降级为无锁执行）。
func globalRedis() RoundLock {
	if global.App.Redis == nil {
		return nil
	}
	return redisRoundLock{client: global.App.Redis}
}

// globalLog 生产日志函数（logrus Info 语义）。
var globalLog = func(msg string) {
	if global.App.Log != nil {
		global.App.Log.Info(msg)
	}
}

// inspectionNotify 巡检告警渠道通知（alert.NotifyFunc 生产实现）：
// 复用 pkg/notifier 的运行时通知配置与钉钉/企微渠道。
//
// 不直接调 notifier.SendMessage：该函数按工单语义拼接
// "工单地址：/orders/{orderID}" 链接并按用户名查邮箱——巡检告警无工单
// 上下文、无指定接收人列表，复用会产生死链接；故经 LoadRuntimeNotifyConfig
// 取渠道配置后直接走 webhook 通知器。邮件渠道需收件人列表（告警暂无
// 收件人语义），钉住后续演进（如通知配置增加巡检告警收件组）。
func inspectionNotify(a alert.InspectionAlert) {
	if global.App == nil {
		return
	}
	runtimeCfg, err := notifier.LoadRuntimeNotifyConfig()
	if err != nil {
		productionLog("巡检告警读取通知配置失败: %v", err)
		return
	}

	subject := fmt.Sprintf("【GoRDS巡检告警】instance=%d", a.InstanceID)
	if runtimeCfg.DingTalk.Enable {
		ding := notifier.NewDingTalkNotifier(notifier.DingTalkNotifierConfig{Webhook: runtimeCfg.DingTalk.Webhook})
		if err := ding.SendMessage(subject, nil, a.Message); err != nil {
			productionLog("巡检告警钉钉发送失败: %v", err)
		}
	}
	if runtimeCfg.Wechat.Enable {
		wechat := notifier.NewWechatNotifier(notifier.WechatNotifierConfig{Webhook: runtimeCfg.Wechat.Webhook})
		if err := wechat.SendMessage(subject, nil, a.Message); err != nil {
			productionLog("巡检告警企微发送失败: %v", err)
		}
	}
}
