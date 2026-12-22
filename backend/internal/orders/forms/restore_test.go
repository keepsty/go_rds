package forms

// 恢复工单表单绑定校验测试（阶段 F3）。
// RESTORE 不走通用创建入口（CreateOrderForm 的 sql_type oneof 保持
// DML/DDL/EXPORT），专用表单必填项在此覆盖。

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func bindRestoreForm(t *testing.T, body string) error {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest("POST", "/api/v1/orders/restore", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	var form CreateRestoreOrderForm
	return c.ShouldBind(&form)
}

func TestCreateRestoreOrderFormBinding(t *testing.T) {
	gin.SetMode(gin.TestMode)

	valid := `{"title":"恢复 app 库","backup_record_id":1,"target_instance_id":"11111111-2222-3333-4444-555555555555","restore_scope":"整库覆盖"}`
	if err := bindRestoreForm(t, valid); err != nil {
		t.Fatalf("合法表单不应报错，实际 %v", err)
	}

	cases := map[string]string{
		"缺title":              `{"backup_record_id":1,"target_instance_id":"11111111-2222-3333-4444-555555555555"}`,
		"缺backup_record_id":   `{"title":"恢复工单","target_instance_id":"11111111-2222-3333-4444-555555555555"}`,
		"缺target_instance_id": `{"title":"恢复工单","backup_record_id":1}`,
		"target非uuid":         `{"title":"恢复工单","backup_record_id":1,"target_instance_id":"not-uuid"}`,
		"backup_record_id非法":  `{"title":"恢复工单","backup_record_id":0,"target_instance_id":"11111111-2222-3333-4444-555555555555"}`,
	}
	for name, body := range cases {
		if err := bindRestoreForm(t, body); err == nil {
			t.Errorf("%s 应校验失败", name)
		}
	}
}
