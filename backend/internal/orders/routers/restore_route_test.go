package routers

// 恢复工单路由管理员门禁测试（阶段 F3，plan.md 10.4 恢复安全）。
//
// POST /api/v1/orders/restore 挂 middleware.HasAdminPermission：
// 未认证 → 401；非超级管理员 → 403；超级管理员 → 进入 handler。
// JWT claims 经 gin-jwt 的 JWT_PAYLOAD context 键注入（离线，不签真 token），
// insight_users 表用 sqlite 内存库最小投影。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	jwt "github.com/appleboy/gin-jwt/v2"
	"github.com/gin-gonic/gin"
	"github.com/keepsty/go_rds/internal/global"
	"github.com/keepsty/go_rds/middleware"

	"github.com/sirupsen/logrus"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var restoreRouteTestMu sync.Mutex

func setupRestoreRouteTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	restoreRouteTestMu.Lock()
	t.Cleanup(restoreRouteTestMu.Unlock)

	db, err := gorm.Open(sqlite.Open("file:restore_route_test?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite failed: %v", err)
	}
	if err := db.Exec(`
		CREATE TABLE IF NOT EXISTS insight_users (
			id INTEGER PRIMARY KEY,
			username TEXT,
			is_superuser INTEGER DEFAULT 0
		);
	`).Error; err != nil {
		t.Fatalf("create insight_users failed: %v", err)
	}
	if err := db.Exec("DELETE FROM insight_users").Error; err != nil {
		t.Fatalf("clean insight_users failed: %v", err)
	}
	oldDB, oldLog := global.App.DB, global.App.Log
	global.App.DB = db
	if global.App.Log == nil {
		global.App.Log = logrus.New()
	}
	t.Cleanup(func() { global.App.DB, global.App.Log = oldDB, oldLog })
	return db
}

func seedRouteUser(t *testing.T, db *gorm.DB, username string, superuser bool) {
	t.Helper()
	super := 0
	if superuser {
		super = 1
	}
	if err := db.Exec(
		"INSERT INTO insight_users (username, is_superuser) VALUES (?, ?)",
		username, super,
	).Error; err != nil {
		t.Fatalf("seed user failed: %v", err)
	}
}

func performRestoreRoute(t *testing.T, db *gorm.DB, username string) *httptest.ResponseRecorder {
	t.Helper()

	r := gin.New()
	// 注入 JWT claims（模拟 JWT 中间件产出）
	claimsInject := func(c *gin.Context) {
		if username != "" {
			c.Set("JWT_PAYLOAD", jwt.MapClaims{"id": username})
		}
		c.Next()
	}
	r.POST("/api/v1/orders/restore", claimsInject, middleware.HasAdminPermission(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"code": 200})
	})

	body := `{"title":"恢复工单","backup_record_id":1,"target_instance_id":"11111111-2222-3333-4444-555555555555"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orders/restore", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRestoreRouteRequiresAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := setupRestoreRouteTestDB(t)
	seedRouteUser(t, db, "normaluser", false)

	w := performRestoreRoute(t, db, "normaluser")
	if w.Code != http.StatusForbidden {
		t.Fatalf("非管理员应 403，实际 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "无权限") {
		t.Errorf("403 响应应含无权限提示，实际 %q", w.Body.String())
	}
}

func TestRestoreRouteAllowsSuperuser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := setupRestoreRouteTestDB(t)
	seedRouteUser(t, db, "superadmin", true)

	w := performRestoreRoute(t, db, "superadmin")
	if w.Code != http.StatusOK {
		t.Fatalf("超级管理员应进入 handler（200），实际 %d，body %s", w.Code, w.Body.String())
	}
}

func TestRestoreRouteRejectsUnauthenticated(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := setupRestoreRouteTestDB(t)

	w := performRestoreRoute(t, db, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未认证应 401，实际 %d", w.Code)
	}
}
