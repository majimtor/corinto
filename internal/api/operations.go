package api

import (
	"net/http"
	"time"

	"github.com/majimtor/corinto/contract"
	"github.com/majimtor/corinto/internal/auth"
)

// operations returns what serves each operation of the contract, by the
// identifier the contract gives it.
func operations(document []byte, settings Settings, now func() time.Time) map[string]http.Handler {
	links := links{store: settings.Links, now: now}
	metrics := metrics{
		links: settings.Links, inbox: settings.Inbox, aggregates: settings.Aggregates, conversions: settings.Conversions,
	}
	ingestion := ingestion{inbox: settings.Inbox, aggregates: settings.Aggregates}
	sources := sources{store: settings.Sources, received: settings.Receipts}
	reception := &reception{
		sources: settings.Sources, receptions: settings.Receptions, unread: settings.Unread,
		trusted: settings.TrustedProxies, now: now,
	}
	return map[string]http.Handler{
		"getHealth":   http.HandlerFunc(getHealth),
		"getContract": getContract(document),
		"getKey":      http.HandlerFunc(getKey),
		"createLink":  http.HandlerFunc(links.create),
		"getLink":     http.HandlerFunc(links.get),
		"listLinks":   http.HandlerFunc(links.list),
		"updateLink":  http.HandlerFunc(links.update),
		"disableLink": http.HandlerFunc(links.disable),
		"enableLink":  http.HandlerFunc(links.enable),
		"deleteLink":  http.HandlerFunc(links.delete),

		"getLinkMetricsSummary":     http.HandlerFunc(metrics.summary),
		"getLinkMetricsSeries":      http.HandlerFunc(metrics.series),
		"getLinkMetricsBreakdown":   http.HandlerFunc(metrics.breakdown),
		"getLinkMetricsConversions": http.HandlerFunc(metrics.reported),
		"getIngestionStatus":        http.HandlerFunc(ingestion.status),

		"createWebhookSource":  http.HandlerFunc(sources.create),
		"listWebhookSources":   http.HandlerFunc(sources.list),
		"getWebhookSource":     http.HandlerFunc(sources.get),
		"disableWebhookSource": http.HandlerFunc(sources.disable),
		"enableWebhookSource":  http.HandlerFunc(sources.enable),
		"deleteWebhookSource":  http.HandlerFunc(sources.delete),

		"listWebhookReceipts":        http.HandlerFunc(sources.receipts),
		"getWebhookSourceReceptions": http.HandlerFunc(sources.receptions),

		receiving:                     reception,
		"getConversionReportedSchema": servesSchema(contract.ConversionReported),
	}
}

// getKey says which key the request was made with: what a client asks to
// check its key before it relies on it.
func getKey(w http.ResponseWriter, r *http.Request) {
	principal := principalOf(r.Context())
	writeJSON(w, http.StatusOK, struct {
		ID          string       `json:"id"`
		WorkspaceID string       `json:"workspace_id"`
		Scopes      []auth.Scope `json:"scopes"`
		ExpiresAt   *time.Time   `json:"expires_at"`
	}{principal.KeyID, principal.WorkspaceID, principal.Scopes, principal.ExpiresAt})
}

// getHealth says that the process answers. Whether it can do its work is
// what the readiness endpoint says, on the port of the probes.
func getHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Status string `json:"status"`
	}{"ok"})
}

// getContract serves the document the requests are validated against, byte
// for byte as the binary embeds it.
func getContract(document []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		// A client that went away cannot be told so.
		_, _ = w.Write(document)
	})
}
