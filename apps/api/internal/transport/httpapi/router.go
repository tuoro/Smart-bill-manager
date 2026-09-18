package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	postgresqladapter "github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/system"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/accounts"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/allocations"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/auth"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/bootstrap"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatconnectors"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/chatintake"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/documents"
	applicationemails "github.com/tuoro/smart-bill-manager/apps/api/internal/application/emails"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/insights"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/invoicematerials"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/mailsync"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/materialexports"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/providers"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/reimbursements"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/reviews"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/application/trips"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
	"github.com/tuoro/smart-bill-manager/apps/api/internal/ports"
)

const (
	sessionCookieName = "sbm_session"
	csrfCookieName    = "sbm_csrf"
)

type HealthChecker interface {
	Ping(ctx context.Context) error
}

type ReadinessChecker interface {
	Ready(ctx context.Context) error
}

type Config struct {
	CookieSecure bool
	Version      string
	WebDistPath  string
}

type Server struct {
	accounts           accounts.Service
	auth               auth.Service
	health             HealthChecker
	readiness          ReadinessChecker
	ids                system.IDGenerator
	logger             *slog.Logger
	config             Config
	upload             documents.UploadService
	documents          documents.QueryService
	jobActions         documents.ActionService
	deletions          documents.DeletionService
	providers          providers.Service
	reviews            reviews.Service
	facts              reviews.FactService
	invoiceMaterials   invoicematerials.Service
	allocations        allocations.Service
	emails             applicationemails.Service
	trips              trips.Service
	reimbursements     reimbursements.Service
	insights           insights.Service
	chatIntake         chatintake.Service
	chatConnectors     chatconnectors.Service
	mailSync           mailsync.Service
	exports            *materialexports.Service
	setup              bootstrap.Service
	setupInspector     SetupInspector
	databaseSettings   DatabaseSettingsStore
	databaseConnection postgresqladapter.Config
	spa                http.Handler
}

func NewServer(
	authService auth.Service,
	accountService accounts.Service,
	uploadService documents.UploadService,
	documentQueries documents.QueryService,
	jobActions documents.ActionService,
	documentDeletions documents.DeletionService,
	providerService providers.Service,
	reviewService reviews.Service,
	factService reviews.FactService,
	invoiceMaterialService invoicematerials.Service,
	allocationService allocations.Service,
	emailService applicationemails.Service,
	tripService trips.Service,
	reimbursementService reimbursements.Service,
	insightService insights.Service,
	chatIntakeService chatintake.Service,
	chatConnectorService chatconnectors.Service,
	mailSyncService mailsync.Service,
	exportService *materialexports.Service,
	setupService bootstrap.Service,
	setupInspector SetupInspector,
	databaseSettings DatabaseSettingsStore,
	databaseConnection postgresqladapter.Config,
	health HealthChecker,
	readiness ReadinessChecker,
	logger *slog.Logger,
	config Config,
) (*Server, error) {
	spa, err := newSPAHandler(config.WebDistPath)
	if err != nil {
		return nil, fmt.Errorf("configure web application: %w", err)
	}
	return &Server{
		accounts:           accountService,
		chatIntake:         chatIntakeService,
		chatConnectors:     chatConnectorService,
		mailSync:           mailSyncService,
		auth:               authService,
		upload:             uploadService,
		documents:          documentQueries,
		jobActions:         jobActions,
		deletions:          documentDeletions,
		providers:          providerService,
		reviews:            reviewService,
		facts:              factService,
		invoiceMaterials:   invoiceMaterialService,
		allocations:        allocationService,
		emails:             emailService,
		trips:              tripService,
		reimbursements:     reimbursementService,
		insights:           insightService,
		exports:            exportService,
		setup:              setupService,
		setupInspector:     setupInspector,
		databaseSettings:   databaseSettings,
		databaseConnection: databaseConnection,
		health:             health,
		readiness:          readiness,
		ids:                system.IDGenerator{},
		logger:             logger,
		config:             config,
		spa:                spa,
	}, nil
}

func (s *Server) Handler() http.Handler {
	router := http.NewServeMux()
	router.HandleFunc("GET /api/v1/health", s.healthHandler)
	router.HandleFunc("GET /api/v1/ready", s.readinessHandler)
	router.HandleFunc("POST /api/v1/session/login", s.loginHandler)
	router.HandleFunc("POST /api/v1/session/workspaces", s.workspaceChoicesHandler)
	router.HandleFunc("GET /api/v1/setup", s.setupHandler)
	router.HandleFunc("POST /api/v1/setup", s.createSetupHandler)
	router.HandleFunc("POST /api/v1/invitations/check", s.checkInvitationHandler)
	router.HandleFunc("POST /api/v1/invitations/accept", s.acceptInvitationHandler)
	router.Handle("GET /api/v1/members", s.requireSession(http.HandlerFunc(s.membersHandler)))
	router.Handle("PATCH /api/v1/members/{user_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.changeMemberHandler))))
	router.Handle("GET /api/v1/member-invitations", s.requireSession(http.HandlerFunc(s.invitationsHandler)))
	router.Handle("GET /api/v1/members/{user_id}", s.requireSession(http.HandlerFunc(s.memberHandler)))
	router.Handle("GET /api/v1/member-invitations/{invitation_id}", s.requireSession(http.HandlerFunc(s.invitationHandler)))
	router.Handle("POST /api/v1/member-invitations", s.requireSession(s.requireCSRF(http.HandlerFunc(s.createInvitationHandler))))
	router.Handle("POST /api/v1/member-invitations/{invitation_id}/revoke", s.requireSession(s.requireCSRF(http.HandlerFunc(s.revokeInvitationHandler))))
	router.Handle("GET /api/v1/settings/database", s.requireSession(http.HandlerFunc(s.databaseSettingsHandler)))
	router.Handle("POST /api/v1/settings/database", s.requireSession(s.requireCSRF(http.HandlerFunc(s.updateDatabaseSettingsHandler))))
	router.Handle("POST /api/v1/account/password", s.requireSession(s.requireCSRF(http.HandlerFunc(s.changePasswordHandler))))
	router.Handle("GET /api/v1/chat-bindings", s.requireSession(http.HandlerFunc(s.chatBindingsHandler)))
	router.Handle("DELETE /api/v1/chat-bindings/{platform}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteChatBindingHandler))))
	router.Handle("POST /api/v1/chat-binding-codes", s.requireSession(s.requireCSRF(http.HandlerFunc(s.createChatBindingCodeHandler))))
	router.Handle("GET /api/v1/chat-connectors", s.requireSession(http.HandlerFunc(s.listChatConnectorsHandler)))
	router.Handle("POST /api/v1/chat-connectors", s.requireSession(s.requireCSRF(http.HandlerFunc(s.createChatConnectorHandler))))
	router.Handle("GET /api/v1/chat-connectors/{connector_id}", s.requireSession(http.HandlerFunc(s.chatConnectorHandler)))
	router.Handle("PUT /api/v1/chat-connectors/{connector_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.updateChatConnectorHandler))))
	router.Handle("DELETE /api/v1/chat-connectors/{connector_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteChatConnectorHandler))))
	router.Handle("POST /api/v1/chat-connectors/{connector_id}/detect", s.requireSession(s.requireCSRF(s.chatConnectorAction(func(r *http.Request, t domain.TenantContext, id string) (chatconnectors.Public, error) {
		return s.chatConnectors.Detect(r.Context(), t, id)
	}))))
	router.Handle("POST /api/v1/chat-connectors/{connector_id}/activate", s.requireSession(s.requireCSRF(s.chatConnectorAction(func(r *http.Request, t domain.TenantContext, id string) (chatconnectors.Public, error) {
		return s.chatConnectors.Activate(r.Context(), t, id)
	}))))
	router.Handle("POST /api/v1/chat-connectors/{connector_id}/deactivate", s.requireSession(s.requireCSRF(s.chatConnectorAction(func(r *http.Request, t domain.TenantContext, id string) (chatconnectors.Public, error) {
		return s.chatConnectors.Deactivate(r.Context(), t, id)
	}))))
	router.Handle("GET /api/v1/session", s.requireSession(http.HandlerFunc(s.sessionHandler)))
	router.Handle("DELETE /api/v1/session", s.requireSession(s.requireCSRF(http.HandlerFunc(s.logoutHandler))))
	router.Handle("POST /api/v1/documents", s.requireSession(s.requireCSRF(http.HandlerFunc(s.uploadDocumentHandler))))
	router.Handle("POST /api/v1/email-sources", s.requireSession(s.requireCSRF(http.HandlerFunc(s.registerEmailSourceHandler))))
	router.Handle("GET /api/v1/email-sources", s.requireSession(http.HandlerFunc(s.listEmailSourcesHandler)))
	router.Handle("PUT /api/v1/email-sources/{source_id}/credentials", s.requireSession(s.requireCSRF(http.HandlerFunc(s.setEmailSourceCredentialsHandler))))
	router.Handle("POST /api/v1/email-sources/{source_id}/detect", s.requireSession(s.requireCSRF(s.emailSourceAction(func(r *http.Request, t domain.TenantContext, id string) (ports.EmailSource, error) {
		return s.mailSync.Detect(r.Context(), t, id)
	}))))
	router.Handle("POST /api/v1/email-sources/{source_id}/activate", s.requireSession(s.requireCSRF(s.emailSourceAction(func(r *http.Request, t domain.TenantContext, id string) (ports.EmailSource, error) {
		return s.mailSync.Activate(r.Context(), t, id)
	}))))
	router.Handle("POST /api/v1/email-sources/{source_id}/deactivate", s.requireSession(s.requireCSRF(s.emailSourceAction(func(r *http.Request, t domain.TenantContext, id string) (ports.EmailSource, error) {
		return s.mailSync.Deactivate(r.Context(), t, id)
	}))))
	router.Handle("POST /api/v1/email-sources/{source_id}/sync", s.requireSession(s.requireCSRF(s.emailSourceAction(func(r *http.Request, t domain.TenantContext, id string) (ports.EmailSource, error) {
		return s.mailSync.SyncNow(r.Context(), t, id)
	}))))
	router.Handle("DELETE /api/v1/email-sources/{source_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteEmailSourceHandler))))
	router.Handle("GET /api/v1/email-sources/{source_id}/messages", s.requireSession(http.HandlerFunc(s.listEmailMessagesHandler)))
	router.Handle("GET /api/v1/email-messages/{message_id}/raw", s.requireSession(http.HandlerFunc(s.downloadEmailMessageHandler)))
	router.Handle("GET /api/v1/email-attachments/{attachment_id}/content", s.requireSession(http.HandlerFunc(s.downloadEmailAttachmentHandler)))
	router.Handle("DELETE /api/v1/documents/{document_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteDocumentHandler))))
	router.Handle("GET /api/v1/documents/{document_id}/content", s.requireSession(http.HandlerFunc(s.downloadDocumentHandler)))
	router.Handle("GET /api/v1/documents/{document_id}/pages/{page_number}/content", s.requireSession(http.HandlerFunc(s.downloadDocumentPageHandler)))
	router.Handle("GET /api/v1/documents/{document_id}", s.requireSession(http.HandlerFunc(s.getDocumentHandler)))
	router.Handle("GET /api/v1/jobs", s.requireSession(http.HandlerFunc(s.listJobsHandler)))
	router.Handle("GET /api/v1/jobs/{job_id}", s.requireSession(http.HandlerFunc(s.getJobHandler)))
	router.Handle("POST /api/v1/jobs/{job_id}/cancel", s.requireSession(s.requireCSRF(http.HandlerFunc(s.cancelJobHandler))))
	router.Handle("POST /api/v1/jobs/{job_id}/retry", s.requireSession(s.requireCSRF(http.HandlerFunc(s.retryJobHandler))))
	router.Handle("POST /api/v1/jobs/{job_id}/manual-review", s.requireSession(s.requireCSRF(http.HandlerFunc(s.startManualReviewHandler))))
	router.Handle("GET /api/v1/reviews/{job_id}", s.requireSession(http.HandlerFunc(s.getReviewHandler)))
	router.Handle("GET /api/v1/claim-sets/{claim_set_id}", s.requireSession(http.HandlerFunc(s.getClaimSetHandler)))
	router.Handle("POST /api/v1/reviews/{job_id}/revisions", s.requireSession(s.requireCSRF(http.HandlerFunc(s.reviseReviewHandler))))
	router.Handle("POST /api/v1/reviews/{job_id}/confirm", s.requireSession(s.requireCSRF(http.HandlerFunc(s.confirmReviewHandler))))
	router.Handle("POST /api/v1/reviews/{job_id}/reject", s.requireSession(s.requireCSRF(http.HandlerFunc(s.rejectReviewHandler))))
	router.Handle("GET /api/v1/payments", s.requireSession(http.HandlerFunc(s.listPaymentsHandler)))
	router.Handle("GET /api/v1/payments/{payment_id}", s.requireSession(http.HandlerFunc(s.getPaymentHandler)))
	router.Handle("GET /api/v1/facts/{fact_type}/{fact_id}/correction", s.requireSession(http.HandlerFunc(s.getFactCorrectionHandler)))
	router.Handle("GET /api/v1/facts/{fact_type}/{fact_id}/correction/history", s.requireSession(http.HandlerFunc(s.getFactCorrectionHistoryHandler)))
	router.Handle("POST /api/v1/facts/{fact_type}/{fact_id}/correction/preview", s.requireSession(s.requireCSRF(http.HandlerFunc(s.previewFactCorrectionHandler))))
	router.Handle("POST /api/v1/facts/{fact_type}/{fact_id}/correction", s.requireSession(s.requireCSRF(http.HandlerFunc(s.confirmFactCorrectionHandler))))
	router.Handle("DELETE /api/v1/payments/{payment_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deletePaymentHandler))))
	router.Handle("GET /api/v1/invoices", s.requireSession(http.HandlerFunc(s.listInvoicesHandler)))
	router.Handle("GET /api/v1/invoices/{invoice_id}", s.requireSession(http.HandlerFunc(s.getInvoiceHandler)))
	router.Handle("GET /api/v1/invoices/{invoice_id}/materials", s.requireSession(http.HandlerFunc(s.getInvoiceMaterialsHandler)))
	router.Handle("GET /api/v1/invoices/{invoice_id}/material-candidates", s.requireSession(http.HandlerFunc(s.listMaterialCandidatesHandler)))
	router.Handle("POST /api/v1/invoices/{invoice_id}/materials", s.requireSession(s.requireCSRF(http.HandlerFunc(s.addInvoiceMaterialHandler))))
	router.Handle("POST /api/v1/invoices/{invoice_id}/materials/upload", s.requireSession(s.requireCSRF(http.HandlerFunc(s.uploadInvoiceMaterialHandler))))
	router.Handle("POST /api/v1/invoices/{invoice_id}/materials/{link_id}/remove", s.requireSession(s.requireCSRF(http.HandlerFunc(s.removeInvoiceMaterialHandler))))
	router.Handle("DELETE /api/v1/invoices/{invoice_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteInvoiceHandler))))
	router.Handle("GET /api/v1/trips", s.requireSession(http.HandlerFunc(s.listTripsHandler)))
	router.Handle("POST /api/v1/trips", s.requireSession(s.requireCSRF(http.HandlerFunc(s.createTripHandler))))
	router.Handle("PATCH /api/v1/trips/{trip_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.editTripHandler))))
	router.Handle("GET /api/v1/trip-evidence", s.requireSession(http.HandlerFunc(s.listTripEvidenceHandler)))
	router.Handle("DELETE /api/v1/trip-evidence/{evidence_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteTripEvidenceHandler))))
	router.Handle("POST /api/v1/trip-material-assignments", s.requireSession(s.requireCSRF(http.HandlerFunc(s.assignTripMaterialHandler))))
	router.Handle("POST /api/v1/payments/{payment_id}/trip-preference", s.requireSession(s.requireCSRF(http.HandlerFunc(s.tripPreferenceHandler))))
	router.Handle("POST /api/v1/invoices/{invoice_id}/trip-preference", s.requireSession(s.requireCSRF(http.HandlerFunc(s.tripPreferenceHandler))))
	router.Handle("DELETE /api/v1/trips/{trip_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteTripHandler))))
	router.Handle("GET /api/v1/trips/{trip_id}/attribution-candidates", s.requireSession(http.HandlerFunc(s.listTripAttributionCandidatesHandler)))
	router.Handle("POST /api/v1/trip-assignments", s.requireSession(s.requireCSRF(http.HandlerFunc(s.assignTripFactHandler))))
	router.Handle("POST /api/v1/reimbursement-previews", s.requireSession(s.requireCSRF(http.HandlerFunc(s.previewReimbursementHandler))))
	router.Handle("POST /api/v1/reimbursements", s.requireSession(s.requireCSRF(http.HandlerFunc(s.submitReimbursementHandler))))
	router.Handle("GET /api/v1/reimbursements", s.requireSession(http.HandlerFunc(s.listReimbursementsHandler)))
	router.Handle("GET /api/v1/reimbursements/{reimbursement_id}", s.requireSession(http.HandlerFunc(s.getReimbursementHandler)))
	router.Handle("POST /api/v1/reimbursements/{reimbursement_id}/status-decisions", s.requireSession(s.requireCSRF(http.HandlerFunc(s.changeReimbursementStatusHandler))))
	router.Handle("GET /api/v1/insights", s.requireSession(http.HandlerFunc(s.queryInsightsHandler)))
	router.Handle("POST /api/v1/material-exports/preview", s.requireSession(s.requireCSRF(http.HandlerFunc(s.previewMaterialExportHandler))))
	router.Handle("POST /api/v1/material-exports", s.requireSession(s.requireCSRF(http.HandlerFunc(s.prepareMaterialExportHandler))))
	router.Handle("GET /api/v1/material-exports/{export_id}/content", s.requireSession(http.HandlerFunc(s.downloadMaterialExportHandler)))
	router.Handle("DELETE /api/v1/material-exports/{export_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.cancelMaterialExportHandler))))
	router.Handle("GET /api/v1/allocations/{fact_type}/{fact_id}", s.requireSession(http.HandlerFunc(s.getAllocationWorkspaceHandler)))
	router.Handle("POST /api/v1/facts/{fact_type}/{fact_id}/bad-debt", s.requireSession(s.requireCSRF(http.HandlerFunc(s.setBadDebtHandler))))
	router.Handle("GET /api/v1/allocations/{fact_type}/{fact_id}/targets", s.requireSession(http.HandlerFunc(s.searchAllocationTargetsHandler)))
	router.Handle("POST /api/v1/allocations/{fact_type}/{fact_id}/adjustments", s.requireSession(s.requireCSRF(http.HandlerFunc(s.adjustAllocationHandler))))
	router.Handle("GET /api/v1/provider-configs", s.requireSession(http.HandlerFunc(s.listProviderConfigsHandler)))
	router.Handle("POST /api/v1/provider-configs", s.requireSession(s.requireCSRF(http.HandlerFunc(s.createProviderConfigHandler))))
	router.Handle("POST /api/v1/provider-configs/{provider_config_id}/detect", s.requireSession(s.requireCSRF(http.HandlerFunc(s.detectProviderConfigHandler))))
	router.Handle("POST /api/v1/provider-configs/{provider_config_id}/activate", s.requireSession(s.requireCSRF(http.HandlerFunc(s.activateProviderConfigHandler))))
	router.Handle("PUT /api/v1/provider-configs/{provider_config_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.updateProviderConfigHandler))))
	router.Handle("DELETE /api/v1/provider-configs/{provider_config_id}", s.requireSession(s.requireCSRF(http.HandlerFunc(s.deleteProviderConfigHandler))))
	router.Handle("GET /", s.spa)
	return s.securityHeaders(s.requestContext(s.recoverPanic(router)))
}

func (s *Server) healthHandler(response http.ResponseWriter, request *http.Request) {
	if err := s.health.Ping(request.Context()); err != nil {
		writeError(response, request, err)
		return
	}
	writeJSON(response, http.StatusOK, map[string]string{"status": "ok", "version": s.config.Version})
}

func (s *Server) readinessHandler(response http.ResponseWriter, request *http.Request) {
	if err := s.readiness.Ready(request.Context()); err != nil {
		writeError(response, request, domain.NewRuleError("not_ready", "服务尚未就绪", domain.ErrUnavailable))
		return
	}
	writeJSON(response, http.StatusOK, map[string]string{"status": "ready", "version": s.config.Version})
}

func (s *Server) requestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		requestID, err := s.ids.NewID()
		if err != nil {
			http.Error(response, "request id unavailable", http.StatusInternalServerError)
			return
		}
		response.Header().Set("X-Request-ID", requestID)
		ctx := context.WithValue(request.Context(), requestIDKey, requestID)
		next.ServeHTTP(response, request.WithContext(ctx))
	})
}

func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				s.logger.Error("http panic", "request_id", requestIDFromRequest(request), "stack", string(debug.Stack()))
				writeError(response, request, domain.NewRuleError("internal_error", "服务暂时无法完成请求", nil))
			}
		}()
		next.ServeHTTP(response, request)
	})
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("X-Content-Type-Options", "nosniff")
		response.Header().Set("Referrer-Policy", "no-referrer")
		response.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		response.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
		response.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		if s.config.CookieSecure {
			response.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		if strings.HasPrefix(request.URL.Path, "/api/") {
			response.Header().Set("Cache-Control", "no-store")
			response.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		} else {
			response.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; connect-src 'self'; font-src 'self'; form-action 'self'; frame-ancestors 'none'; frame-src 'self'; img-src 'self' data: blob:; object-src 'none'; script-src 'self'; style-src 'self'")
		}
		next.ServeHTTP(response, request)
	})
}

func (s *Server) requireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		cookie, err := request.Cookie(sessionCookieName)
		if err != nil {
			writeError(response, request, domain.ErrUnauthenticated)
			return
		}
		principal, err := s.auth.Authenticate(request.Context(), cookie.Value)
		if err != nil {
			writeError(response, request, err)
			return
		}
		next.ServeHTTP(response, request.WithContext(withPrincipal(request.Context(), principal)))
	})
}

func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		principal, ok := principalFromRequest(request)
		if !ok {
			writeError(response, request, domain.ErrUnauthenticated)
			return
		}
		if err := s.auth.VerifyCSRF(principal, request.Header.Get("X-CSRF-Token")); err != nil {
			writeError(response, request, err)
			return
		}
		next.ServeHTTP(response, request)
	})
}

func (s *Server) setSessionCookies(response http.ResponseWriter, view auth.SessionView) {
	maxAge := max(int(time.Until(view.ExpiresAt).Seconds()), 1)
	http.SetCookie(response, &http.Cookie{
		Name: sessionCookieName, Value: view.SessionToken, Path: "/",
		Expires: view.ExpiresAt, MaxAge: maxAge, Secure: s.config.CookieSecure,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	http.SetCookie(response, &http.Cookie{
		Name: csrfCookieName, Value: view.CSRFToken, Path: "/",
		Expires: view.ExpiresAt, MaxAge: maxAge, Secure: s.config.CookieSecure,
		HttpOnly: false, SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) clearSessionCookies(response http.ResponseWriter) {
	for _, name := range []string{sessionCookieName, csrfCookieName} {
		http.SetCookie(response, &http.Cookie{
			Name: name, Value: "", Path: "/", MaxAge: -1,
			Secure: s.config.CookieSecure, HttpOnly: name == sessionCookieName,
			SameSite: http.SameSiteStrictMode,
		})
	}
}

func tenantContext(principal ports.SessionPrincipal) domain.TenantContext {
	return domain.TenantContext{TenantID: principal.TenantID, UserID: principal.UserID, Role: principal.Role}
}
