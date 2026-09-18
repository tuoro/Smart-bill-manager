package httpapi

import (
	"net/http"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatconnectors"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

func chatConnectorResponse(c chatconnectors.Public) map[string]any {
	return map[string]any{
		"id": c.ID, "platform": c.Platform, "display_name": c.DisplayName, "corp_id": c.CorpID,
		"app_key": c.AppKey, "has_secret": c.HasSecret,
		"detection_status": c.DetectionStatus, "detection_checked_at": c.DetectionAt,
		"detection_message": c.DetectionMessage, "active": c.Active, "version": c.Version,
		"updated_at": c.UpdatedAt,
	}
}

// 目前只有钉钉一个平台；列表按平台取，接口形状为将来留着。
func (s *Server) listChatConnectorsHandler(response http.ResponseWriter, request *http.Request) {
	principal, _ := principalFromRequest(request)
	items, err := s.chatConnectors.List(request.Context(), tenantContext(principal), domain.ChatPlatformDingTalk)
	if err != nil {
		writeError(response, request, err)
		return
	}
	body := make([]map[string]any, 0, len(items))
	for _, item := range items {
		body = append(body, chatConnectorResponse(item))
	}
	writeJSON(response, http.StatusOK, map[string]any{"items": body})
}

func (s *Server) chatConnectorHandler(response http.ResponseWriter, request *http.Request) {
	principal, _ := principalFromRequest(request)
	c, err := s.chatConnectors.Get(request.Context(), tenantContext(principal), request.PathValue("connector_id"))
	if err != nil {
		writeError(response, request, err)
		return
	}
	writeJSON(response, http.StatusOK, chatConnectorResponse(c))
}

// 明文 AppSecret 只在这一次请求里出现，处理完即清零。
func (s *Server) createChatConnectorHandler(response http.ResponseWriter, request *http.Request) {
	principal, _ := principalFromRequest(request)
	var platform, displayName, appKey, appSecret string
	if err := decodeAccountFields(response, request, map[string]any{
		"platform": &platform, "display_name": &displayName, "app_key": &appKey, "app_secret": &appSecret,
	}); err != nil {
		writeError(response, request, err)
		return
	}
	secret := []byte(appSecret)
	defer clear(secret)
	c, err := s.chatConnectors.Create(request.Context(), tenantContext(principal), platform,
		chatconnectors.Credentials{DisplayName: displayName, AppKey: appKey, AppSecret: secret})
	if err != nil {
		writeError(response, request, err)
		return
	}
	writeJSON(response, http.StatusCreated, chatConnectorResponse(c))
}

func (s *Server) updateChatConnectorHandler(response http.ResponseWriter, request *http.Request) {
	principal, _ := principalFromRequest(request)
	var displayName, appKey, appSecret string
	if err := decodeAccountFields(response, request, map[string]any{
		"display_name": &displayName, "app_key": &appKey, "app_secret": &appSecret,
	}); err != nil {
		writeError(response, request, err)
		return
	}
	secret := []byte(appSecret)
	defer clear(secret)
	c, err := s.chatConnectors.Update(request.Context(), tenantContext(principal), request.PathValue("connector_id"),
		chatconnectors.Credentials{DisplayName: displayName, AppKey: appKey, AppSecret: secret})
	if err != nil {
		writeError(response, request, err)
		return
	}
	writeJSON(response, http.StatusOK, chatConnectorResponse(c))
}

func (s *Server) deleteChatConnectorHandler(response http.ResponseWriter, request *http.Request) {
	principal, _ := principalFromRequest(request)
	if err := s.chatConnectors.Delete(request.Context(), tenantContext(principal), request.PathValue("connector_id")); err != nil {
		writeError(response, request, err)
		return
	}
	response.WriteHeader(http.StatusNoContent)
}

func (s *Server) chatConnectorAction(
	action func(*http.Request, domain.TenantContext, string) (chatconnectors.Public, error),
) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		principal, _ := principalFromRequest(request)
		c, err := action(request, tenantContext(principal), request.PathValue("connector_id"))
		if err != nil {
			writeError(response, request, err)
			return
		}
		writeJSON(response, http.StatusOK, chatConnectorResponse(c))
	}
}
