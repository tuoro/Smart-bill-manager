package httpapi

import "testing"

// 凭据端点：要会话、写操作要 CSRF、要集成管理能力；一个工作区可以有多个机器人，
// 按 ID 操作；密钥永不回显。
func TestChatConnectorEndpointsGuardSessionCSRFAndCapability(t *testing.T) {
	f := newHTTPTestFixture(t)
	defer f.store.Close()
	owner := f.login(t, f.owner.TenantID)
	body := map[string]any{"platform": "dingtalk", "display_name": "甲公司", "app_key": "k", "app_secret": "s"}

	assertStatus(t, f.request("GET", "/api/v1/chat-connectors", nil, nil, false, ""), 401)
	assertStatus(t, accountRequest(t, f, "POST", "/api/v1/chat-connectors", body, owner, false), 403)
	empty := decodeMap(t, f.request("GET", "/api/v1/chat-connectors", nil, owner, false, ""))
	if items, _ := empty["items"].([]any); len(items) != 0 {
		t.Fatalf("empty list = %#v", empty)
	}
	assertStatus(t, accountRequest(t, f, "POST", "/api/v1/chat-connectors",
		map[string]any{"platform": "wecom", "display_name": "", "app_key": "k", "app_secret": "s"}, owner, true), 400)

	createdResponse := accountRequest(t, f, "POST", "/api/v1/chat-connectors", body, owner, true)
	assertStatus(t, createdResponse, 201)
	created := decodeMap(t, createdResponse)
	id, _ := created["id"].(string)
	if id == "" || created["display_name"] != "甲公司" || created["app_key"] != "k" || created["has_secret"] != true ||
		created["detection_status"] != "pending" || created["active"] != false {
		t.Fatalf("created = %#v", created)
	}
	if _, leaked := created["app_secret"]; leaked {
		t.Fatal("secret echoed back")
	}
	base := "/api/v1/chat-connectors/" + id
	assertStatus(t, f.request("GET", "/api/v1/chat-connectors/00000000-0000-4000-8000-00000000beef", nil, owner, false, ""), 404)
	// 同一个 AppKey 不能配两次：409，给能看懂的原因。
	assertStatus(t, accountRequest(t, f, "POST", "/api/v1/chat-connectors", body, owner, true), 409)
	// 未检测先启用：409。
	assertStatus(t, f.request("POST", base+"/activate", nil, owner, true, ""), 409)
	detected := decodeMap(t, f.request("POST", base+"/detect", nil, owner, true, ""))
	if detected["detection_status"] != "passed" {
		t.Fatalf("detected = %#v", detected)
	}
	activated := decodeMap(t, f.request("POST", base+"/activate", nil, owner, true, ""))
	if activated["active"] != true {
		t.Fatalf("activated = %#v", activated)
	}
	// 第二家企业的机器人与第一个并存。
	second := decodeMap(t, accountRequest(t, f, "POST", "/api/v1/chat-connectors",
		map[string]any{"platform": "dingtalk", "display_name": "乙公司", "app_key": "k2", "app_secret": "s2"}, owner, true))
	listed := decodeMap(t, f.request("GET", "/api/v1/chat-connectors", nil, owner, false, ""))
	if items, _ := listed["items"].([]any); len(items) != 2 {
		t.Fatalf("list = %#v", listed)
	}
	// 改名、留空密钥：沿用原密钥，检测回到待检测。
	updated := decodeMap(t, accountRequest(t, f, "PUT", "/api/v1/chat-connectors/"+second["id"].(string),
		map[string]any{"display_name": "乙公司总部", "app_key": "k2", "app_secret": ""}, owner, true))
	if updated["display_name"] != "乙公司总部" || updated["has_secret"] != true {
		t.Fatalf("updated = %#v", updated)
	}
	deactivated := decodeMap(t, f.request("POST", base+"/deactivate", nil, owner, true, ""))
	if deactivated["active"] != false {
		t.Fatalf("deactivated = %#v", deactivated)
	}
	assertStatus(t, f.request("DELETE", base, nil, owner, true, ""), 204)
	assertStatus(t, f.request("GET", base, nil, owner, false, ""), 404)
}
