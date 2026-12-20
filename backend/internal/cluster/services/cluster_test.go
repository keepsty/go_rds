package services

import (
	"testing"

	"github.com/keepsty/go_rds/internal/cluster/dao/mysql"
)

// insightRef 构造辅助
func ref(id uint64, hostname string, port int) mysql.InsightInstanceRef {
	return mysql.InsightInstanceRef{ID: id, Hostname: hostname, Port: port}
}

func TestMatchInsightInstanceID(t *testing.T) {
	candidates := []mysql.InsightInstanceRef{
		ref(1, "127.0.0.1", 3306),
		ref(2, "mysql-01.prod", 3307),
		ref(3, "127.0.0.1", 3307),
	}

	cases := []struct {
		name     string
		hostname string
		ip       string
		port     int64
		want     uint64
	}{
		{
			name:     "hostname+port 精确命中",
			hostname: "127.0.0.1",
			ip:       "10.0.0.1",
			port:     3306,
			want:     1,
		},
		{
			name:     "同host不同port不命中",
			hostname: "127.0.0.1",
			ip:       "",
			port:     3308,
			want:     0,
		},
		{
			name:     "同port不同host不命中",
			hostname: "mysql-99.prod",
			ip:       "10.0.0.99",
			port:     3306,
			want:     0,
		},
		{
			name:     "hostname未命中时回退ip命中",
			hostname: "mysql-01.local",
			ip:       "127.0.0.1",
			port:     3306,
			want:     1,
		},
		{
			name:     "hostname优先于ip",
			hostname: "mysql-01.prod",
			ip:       "127.0.0.1",
			port:     3307,
			want:     2,
		},
		{
			name:     "hostname与ip均为空",
			hostname: "",
			ip:       "",
			port:     3306,
			want:     0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := matchInsightInstanceID(tc.hostname, tc.ip, tc.port, candidates)
			if got != tc.want {
				t.Fatalf("matchInsightInstanceID(%q, %q, %d) = %d, want %d",
					tc.hostname, tc.ip, tc.port, got, tc.want)
			}
		})
	}
}

func TestMatchInsightInstanceID_EmptyCandidates(t *testing.T) {
	if got := matchInsightInstanceID("127.0.0.1", "127.0.0.1", 3306, nil); got != 0 {
		t.Fatalf("无候选时应返回 0, got %d", got)
	}
}

func TestMatchInsightInstanceID_BatchMultiInstance(t *testing.T) {
	// 模拟服务层批量配对：多行集群实例各自命中不同平台实例，未匹配行为 0
	candidates := []mysql.InsightInstanceRef{
		ref(1, "127.0.0.1", 3306),
		ref(2, "mysql-01.prod", 3307),
	}
	rows := []struct {
		hostname string
		ip       string
		port     int64
		want     uint64
	}{
		{"127.0.0.1", "10.0.0.1", 3306, 1},
		{"mysql-01.prod", "10.0.0.2", 3307, 2},
		{"mysql-02.prod", "10.0.0.3", 3306, 0},
	}
	for _, r := range rows {
		if got := matchInsightInstanceID(r.hostname, r.ip, r.port, candidates); got != r.want {
			t.Fatalf("row %+v: got %d, want %d", r, got, r.want)
		}
	}
}
