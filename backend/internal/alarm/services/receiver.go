package services

import (
	"errors"

	"github.com/keepsty/go_rds/internal/alarm/forms"
	"github.com/keepsty/go_rds/internal/alarm/models"
	"github.com/keepsty/go_rds/pkg/utils"
)

// 接收组管理（2 号文档 3.5、6 节）
// Webhook/Secret AES-256-GCM 加密存储；API 不返回完整凭证

var (
	ErrReceiverNotFound  = errors.New("接收组不存在")
	ErrReceiverDuplicate = errors.New("同一环境下接收组名称已存在")
)

// validChannel 校验通知渠道（一期：钉钉/微信/邮件，与 pkg/notifier 能力对齐）
func validChannel(channel string) bool {
	switch channel {
	case "dingtalk", "wechat", "email":
		return true
	}
	return false
}

// GetReceivers 分页查询接收组（凭证不回显，json:"-" 已在模型上拦截）
func GetReceivers(pl *forms.ParamReceiverList) (int64, []*models.AlarmReceiver, error) {
	tx := db().Model(&models.AlarmReceiver{})
	if pl.Env != "" {
		tx = tx.Where("env = ?", pl.Env)
	}
	if pl.ServiceType != "" {
		// 接收组无 service_type 维度，该筛选仅保持接口一致性（忽略）
		_ = pl.ServiceType
	}
	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return 0, nil, err
	}
	list := make([]*models.AlarmReceiver, 0, pl.Size)
	if pl.Size > 0 {
		tx = tx.Offset((pl.Page - 1) * pl.Size).Limit(pl.Size)
	}
	if err := tx.Order("id desc").Find(&list).Error; err != nil {
		return 0, nil, err
	}
	return total, list, nil
}

// GetReceiverByID 查询单个接收组
func GetReceiverByID(id uint64) (*models.AlarmReceiver, error) {
	var r models.AlarmReceiver
	if err := db().First(&r, id).Error; err != nil {
		return nil, ErrReceiverNotFound
	}
	return &r, nil
}

// CreateReceiver 创建接收组
func CreateReceiver(f *forms.CreateReceiverForm, username string) error {
	if !models.ValidEnv(f.Env) {
		return errors.New("非法环境: " + f.Env)
	}
	if !validChannel(f.Channel) {
		return errors.New("非法通知渠道: " + f.Channel)
	}
	webhook, err := utils.Encrypt(f.WebhookURL)
	if err != nil {
		return formatErr("加密 webhook 失败", err)
	}
	secret, err := utils.Encrypt(f.Secret)
	if err != nil {
		return formatErr("加密 secret 失败", err)
	}
	enabled := int8(1)
	if f.IsEnabled != nil {
		enabled = *f.IsEnabled
	}
	r := models.AlarmReceiver{
		Env:          f.Env,
		ReceiverName: f.ReceiverName,
		Channel:      f.Channel,
		WebhookURL:   webhook,
		Secret:       secret,
		IsEnabled:    enabled,
		Description:  f.Description,
		CreatedBy:    username,
	}
	if err := db().Create(&r).Error; err != nil {
		if isDuplicateEntry(err) {
			return ErrReceiverDuplicate
		}
		return err
	}
	return nil
}

// UpdateReceiver 更新接收组（webhook/secret 为空表示保持不变）
func UpdateReceiver(id uint64, f *forms.UpdateReceiverForm) error {
	if !validChannel(f.Channel) {
		return errors.New("非法通知渠道: " + f.Channel)
	}
	var r models.AlarmReceiver
	if err := db().First(&r, id).Error; err != nil {
		return ErrReceiverNotFound
	}
	updates := map[string]any{
		"channel":     f.Channel,
		"description": f.Description,
	}
	if f.IsEnabled != nil {
		updates["is_enabled"] = *f.IsEnabled
	}
	if f.WebhookURL != "" {
		webhook, err := utils.Encrypt(f.WebhookURL)
		if err != nil {
			return formatErr("加密 webhook 失败", err)
		}
		updates["webhook_url"] = webhook
	}
	if f.Secret != "" {
		secret, err := utils.Encrypt(f.Secret)
		if err != nil {
			return formatErr("加密 secret 失败", err)
		}
		updates["secret"] = secret
	}
	if err := db().Model(&models.AlarmReceiver{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		return err
	}
	return nil
}

// DeleteReceiver 删除接收组（先解除路由关系）
func DeleteReceiver(id uint64) error {
	var cnt int64
	if err := db().Model(&models.AlarmKeyRoute{}).
		Where("receiver_id = ?", id).Count(&cnt).Error; err != nil {
		return err
	}
	if cnt > 0 {
		return errors.New("接收组已被路由引用，需先解除路由关系")
	}
	res := db().Delete(&models.AlarmReceiver{}, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrReceiverNotFound
	}
	return nil
}

// GetReceiverCredential Worker/测试通知用：解密凭证
func GetReceiverCredential(id uint64) (channel, webhook, secret string, err error) {
	r, gerr := GetReceiverByID(id)
	if gerr != nil {
		return "", "", "", gerr
	}
	if webhook, gerr = utils.Decrypt(r.WebhookURL); gerr != nil {
		return "", "", "", formatErr("解密 webhook 失败", gerr)
	}
	if secret, gerr = utils.Decrypt(r.Secret); gerr != nil {
		return "", "", "", formatErr("解密 secret 失败", gerr)
	}
	return r.Channel, webhook, secret, nil
}
