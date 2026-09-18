package dingtalk

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
)

// 推送只走收件人所在企业的机器人。企业未知的存量绑定只走迁移前那个机器人；两边
// 企业都已知却不同时绝不兜底——那家企业里可能恰好有同 userid 的陌生人。
func TestPickNeverLendsAnotherOrganizationsRobot(t *testing.T) {
	m := NewManager(context.Background(), chatintake.Service{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	corpA := &OpenAPI{appKey: "a"}
	corpB := &OpenAPI{appKey: "b"}
	legacy := &OpenAPI{appKey: "legacy"}
	unknown := &OpenAPI{appKey: "unknown"}
	m.running = map[string]*runningConnector{
		"a":       {tenantID: "t1", api: corpA, corpID: "corp-a"},
		"b":       {tenantID: "t1", api: corpB, corpID: "corp-b"},
		"legacy":  {tenantID: "t2", api: legacy, legacy: true},
		"unknown": {tenantID: "t2", api: unknown},
	}
	cases := []struct {
		tenant, corp string
		want         *OpenAPI
	}{
		{"t1", "corp-a", corpA},
		{"t1", "corp-b", corpB},
		{"t1", "corp-c", nil}, // 企业已知但没有它的机器人：发不出去，不借别家的
		{"t1", "", nil},       // 存量收件人，本工作区没有迁移前的机器人
		{"t2", "", legacy},    // 存量收件人只走迁移前那个机器人
		{"t2", "corp-a", nil}, // 企业未知的新机器人不参与兜底
		{"t3", "corp-a", nil}, // 别的工作区的机器人一概不用
	}
	for _, c := range cases {
		if got := m.pick(c.tenant, c.corp); got != c.want {
			t.Errorf("pick(%s, %q) = %v, want %v", c.tenant, c.corp, got, c.want)
		}
	}
}
