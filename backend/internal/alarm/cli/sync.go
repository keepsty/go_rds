package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Rule Sync CLI 主流程（plan/alarm_platform 3 号文档 6.2 同步流程、§7 发布安全）
//
// 每个 target：
//  1. 拉取完整有效规则（GET /internal/alarm/rules）
//  2. desired_hash 与本地 applied_hash 比较，相同则跳过
//  3. 生成规则 YAML → promtool check rules → 写临时文件 → 原子替换
//  4. 保存上一份成功配置 → reload → 校验 Prometheus 加载状态
//  5. 失败恢复上一份配置并回写 FAILED；成功回写 SUCCESS（applied_hash 仅成功时更新）

// RunTarget 执行一次指定 target 的同步，返回是否发生发布
func RunTarget(cfg *Config, t *Target) (bool, error) {
	payload, err := fetchRules(cfg, t)
	if err != nil {
		return false, fmt.Errorf("拉取规则失败: %w", err)
	}
	st, err := loadState(stateFile(t))
	if err != nil {
		return false, fmt.Errorf("读取本地同步状态失败: %w", err)
	}
	if st.AppliedHash != "" && st.AppliedHash == payload.DesiredHash {
		return false, nil // 无变化，不发布
	}

	yamlBytes, err := renderRules(payload.Env, payload.Rules)
	if err != nil {
		return false, fmt.Errorf("生成规则文件失败: %w", err)
	}

	// 保存上一份成功配置（回滚用）
	prevFile := t.RuleFile + ".prev"
	if _, err := os.Stat(t.RuleFile); err == nil {
		if err := copyFile(t.RuleFile, prevFile); err != nil {
			return false, fmt.Errorf("保存上一份配置失败: %w", err)
		}
	} else {
		_ = os.Remove(prevFile)
	}

	// promtool 校验 + 原子替换（临时文件与目标同目录，rename 原子）
	if err := promtoolCheck(t, yamlBytes); err != nil {
		return false, fmt.Errorf("promtool 校验失败（不替换正式文件）: %w", err)
	}
	if err := atomicWrite(t.RuleFile, yamlBytes); err != nil {
		return false, fmt.Errorf("写入规则文件失败: %w", err)
	}

	batchID := newBatchID()
	publish := func(result, rollback string, applied string, errMsg string) error {
		return reportResult(cfg, &syncResult{
			BatchID: batchID, Env: t.Env, TargetID: t.ID,
			Result: result, AppliedHash: applied,
			TotalRules: len(payload.Rules), ErrorMessage: errMsg,
			RollbackResult: rollback,
			StartedAt:      time.Now().UTC().Format(time.RFC3339),
			FinishedAt:     time.Now().UTC().Format(time.RFC3339),
		})
	}

	// reload + 加载状态校验
	if err := triggerReload(t); err != nil {
		rollbackResult := restorePrev(t)
		_ = publish("FAILED", rollbackResult, "", "reload 失败: "+err.Error())
		return true, fmt.Errorf("reload 失败: %w", err)
	}
	if err := verifyLoaded(t, payload); err != nil {
		rollbackResult := restorePrev(t)
		_ = triggerReload(t) // 恢复后再次 reload
		_ = publish("ROLLED_BACK", rollbackResult, "", "Prometheus 加载校验失败: "+err.Error())
		return true, fmt.Errorf("Prometheus 加载校验失败: %w", err)
	}

	// 成功：更新本地状态 + 回写（回写失败不影响已生效规则，下轮重试）
	_ = saveState(stateFile(t), &state{AppliedHash: payload.DesiredHash})
	if err := publish("SUCCESS", "", payload.DesiredHash, ""); err != nil {
		return true, fmt.Errorf("发布成功但回写失败（下轮重试）: %w", err)
	}
	return true, nil
}

// fetchRules 调用 GoRDS 内部 API 拉取完整有效规则
func fetchRules(cfg *Config, t *Target) (*rulesPayload, error) {
	url := fmt.Sprintf("%s/api/internal/alarm/rules?env=%s&target_id=%s",
		strings.TrimRight(cfg.Gords.APIURL, "/"), t.Env, t.ID)
	body, err := httpGetJSON(url, cfg.Gords.Token)
	if err != nil {
		return nil, err
	}
	p := &rulesPayload{}
	if err := json.Unmarshal(body, p); err != nil {
		return nil, err
	}
	if p.DesiredHash == "" {
		return nil, errors.New("响应缺少 desired_hash")
	}
	return p, nil
}

// syncResult 回写请求（与服务端 SyncResultRequest 对应）
type syncResult struct {
	BatchID        string `json:"batch_id"`
	Env            string `json:"env"`
	TargetID       string `json:"target_id"`
	Result         string `json:"result"`
	AppliedHash    string `json:"applied_hash"`
	TotalRules     int    `json:"total_rules"`
	ErrorMessage   string `json:"error_message"`
	RollbackResult string `json:"rollback_result"`
	StartedAt      string `json:"started_at"`
	FinishedAt     string `json:"finished_at"`
}

func reportResult(cfg *Config, r *syncResult) error {
	url := strings.TrimRight(cfg.Gords.APIURL, "/") + "/api/internal/alarm/sync-result"
	b, _ := json.Marshal(r)
	resp, err := httpDo("POST", url, cfg.Gords.Token, b)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("回写返回 %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	return nil
}

// promtoolCheck promtool check rules（校验失败必须终止发布）
func promtoolCheck(t *Target, yamlBytes []byte) error {
	tmp, err := os.CreateTemp(t.RuleDir, ".alarm_check_*.yml")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(yamlBytes); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()

	cmd := exec.Command(t.Promtool, "check", "rules", tmpPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s", truncate(string(out), 500))
	}
	return nil
}

// atomicWrite 同目录临时文件 + rename 原子替换
func atomicWrite(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".alarm_publish_*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

// restorePrev 恢复上一份成功配置，返回结果描述
func restorePrev(t *Target) string {
	prevFile := t.RuleFile + ".prev"
	if _, err := os.Stat(prevFile); err != nil {
		// 无上一份配置（首次发布失败）：移除本次失败文件，回退到空
		if err := os.Remove(t.RuleFile); err == nil {
			return "RESTORED_EMPTY"
		}
		return "FAILED"
	}
	if err := copyFile(prevFile, t.RuleFile); err != nil {
		return "FAILED"
	}
	_ = os.Remove(prevFile)
	return "RESTORED"
}

// triggerReload POST /-/reload（要求 Prometheus 启用 --web.enable-lifecycle）
func triggerReload(t *Target) error {
	resp, err := httpDo("POST", t.ReloadURL, "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("reload 返回 %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	return nil
}

// verifyLoaded 校验 /api/v1/rules 中本次规则已加载且无错误
func verifyLoaded(t *Target, payload *rulesPayload) error {
	base := strings.TrimSuffix(t.ReloadURL, "/-/reload")
	resp, err := httpDo("GET", base+"/api/v1/rules?type=alert", "", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	// 以期望 Alert 名抽样校验（全部规则中前 5 个 alert 名称应出现在加载结果中）
	text := string(raw)
	want := map[string]struct{}{}
	for i, r := range payload.Rules {
		if i >= 5 && len(want) >= 5 {
			break
		}
		want[r.Alert] = struct{}{}
	}
	for name := range want {
		if !strings.Contains(text, name) {
			return fmt.Errorf("规则 %s 未出现在 Prometheus 加载结果中", name)
		}
	}
	return nil
}

// httpDo / httpGetJSON 通用 HTTP
func httpDo(method, url, token string, body []byte) (*http.Response, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Sync-Token", token)
	}
	return client.Do(req)
}

func httpGetJSON(url, token string) ([]byte, error) {
	resp, err := httpDo("GET", url, token, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	return raw, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func newBatchID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "sync-" + hex.EncodeToString(b)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
