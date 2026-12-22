package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

var errNoTargets = errors.New("配置中未定义任何 target")

// renderRules 将有效规则渲染为 Prometheus Rule YAML（rule group per env）
func renderRules(env string, rules []syncRule) ([]byte, error) {
	var sb strings.Builder
	sb.WriteString("groups:\n")
	sb.WriteString(fmt.Sprintf("  - name: gords_alarm_%s\n", env))
	sb.WriteString("    rules:\n")
	if len(rules) == 0 {
		// 空规则集仍生成合法空组，保证 desired（清空）能发布
		sb.WriteString("      []\n")
		return []byte(sb.String()), nil
	}
	for _, r := range rules {
		sb.WriteString(fmt.Sprintf("      - alert: %s\n", r.Alert))
		sb.WriteString(fmt.Sprintf("        expr: %q\n", r.Expr))
		if r.For != "" {
			sb.WriteString(fmt.Sprintf("        for: %s\n", r.For))
		}
		sb.WriteString("        labels:\n")
		keys := sortedKeys(r.Labels)
		for _, k := range keys {
			sb.WriteString(fmt.Sprintf("          %s: %q\n", k, toStr(r.Labels[k])))
		}
		sb.WriteString("        annotations:\n")
		for _, k := range sortedKeys(r.Annotations) {
			sb.WriteString(fmt.Sprintf("          %s: %q\n", k, toStr(r.Annotations[k])))
		}
	}
	return []byte(sb.String()), nil
}

// syncRule CLI 侧规则结构（与 GoRDS RulesResponse.rules 对应）
type syncRule struct {
	Alert       string         `json:"alert"`
	Expr        string         `json:"expr"`
	For         string         `json:"for"`
	Labels      map[string]any `json:"labels"`
	Annotations map[string]any `json:"annotations"`
}

// rulesPayload GET /internal/alarm/rules 响应
type rulesPayload struct {
	Env         string     `json:"env"`
	TargetID    string     `json:"target_id"`
	DesiredHash string     `json:"desired_hash"`
	Rules       []syncRule `json:"rules"`
}

// state 本地发布状态
type state struct {
	AppliedHash string `json:"applied_hash"`
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func toStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(t)
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// loadState / saveState 本地状态读写（与上一份成功规则文件配对）
func loadState(path string) (*state, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &state{}, nil
		}
		return nil, err
	}
	st := &state{}
	if err := json.Unmarshal(raw, st); err != nil {
		return nil, err
	}
	return st, nil
}

func saveState(path string, st *state) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}
