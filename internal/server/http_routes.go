package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/market"
)

func (a *App) buildMux() http.Handler {
	mux := http.NewServeMux()

	// 1. Official MCP Streamable HTTP transport (/mcp) with localhost protection, client activity tracking & BRC-105 paywall.
	mcpHandler := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return a.mcpSrv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
	mux.Handle("/mcp", a.withAuth(a.withMCPClientTracking(a.withMCPPaywall(mcpHandler))))

	// 2. Auth session (supports BRC-104 mutual auth, local BRC-100 wallet unlock, or bearer login) & pairing.
	mux.HandleFunc("GET /v1/auth/mode", a.handleAuthMode)
	mux.HandleFunc("POST /v1/auth/brc100", a.handleAuthBRC100)
	mux.Handle("POST /v1/auth/session", a.withBRC104Optional(http.HandlerFunc(a.handleAuthSession)))
	mux.HandleFunc("GET /pair", a.handlePair)
	mux.HandleFunc("POST /pair", a.handlePair)

	// 3. Health, discovery, network switchboard, app manifest/icons, public card & A2A Agent Card.
	a.registerDiscoveryAndToolRoutes(mux)
	a.registerNetworkRoutes(mux)

	// 4. Memory, Grounding, Ontology, CLKA Lattice, Bsecret Vault, BRC-167 CHIRP & Receipts REST API.
	a.registerMemoryRESTRoutes(mux)
	a.registerSecurityTrustRoutes(mux)
	a.registerGovernanceRoutes(mux)
	a.registerSecretVaultRoutes(mux)
	mux.HandleFunc("GET /verify", a.handleFragmentVerifyPortal)
	mux.HandleFunc("HEAD /verify", a.handleFragmentVerifyPortal)
	if a.mem != nil && a.mem.Objects() != nil {
		mux.HandleFunc("/chirp/v1/", bstack.ServeChirpObjectsHandler(a.mem.Objects(), a.mem.IsPublicChirp))
	}
	a.registerRepoRoutes(mux)
	a.registerWalletRoutes(mux)

	// 5. Market, Policy, Autonomy, Buyer-TEE Skills & Standing Order routes.
	a.registerMarketAndAutonomyRoutes(mux)
	a.registerSkillRoutes(mux)

	// 6. L0 Transparent LLM Memory Proxy, MCP OAuth 2.1, OpenAPI, Bundled Adapters & Prometheus Metrics.
	a.registerProxyRoutes(mux)
	a.registerOAuthRoutes(mux)
	a.registerAdapterRoutes(mux)
	a.registerMetricsRoutes(mux)
	a.registerDockAndLaunchRoutes(mux)
	a.registerAutonomousRoutes(mux)
	a.registerEmbedRoutes(mux)

	// 7. Svelte 5 Dashboard routes (overlay host runs on its own bare origin — never under /hub/).
	a.registerDashboardUIRoutes(mux)

	return a.withSecurityHeaders(a.withMaxBodyGuard(a.withProtocolVersionGuard(a.withBrowserOriginGuard(mux))))
}

func (a *App) withMaxBodyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		// Only explicit long-lived SSE / streaming proxy / MCP routes clear the server-level ReadTimeout
		// (never clear ReadTimeout based on an untrusted Accept: text/event-stream header on ordinary routes).
		if p == "/events" || strings.HasPrefix(p, "/v1/market/feeds/") || strings.HasPrefix(p, "/v1/proxy/") || p == "/mcp" {
			_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
			if strings.HasPrefix(p, "/v1/proxy/") {
				next.ServeHTTP(w, r)
				return
			}
		}
		if r.Body != nil && r.Body != http.NoBody {
			maxBytes := int64(8 << 20) // 8 MiB default hard HTTP body ceiling
			switch {
			case p == "/v1/capsules/inspect" || p == "/v1/capsules/import" ||
				p == "/v1/memories/inspect-capsule" || p == "/v1/memories/import" ||
				strings.HasPrefix(p, "/chirp/v1/uploads/"):
				maxBytes = 68 << 20 // 68 MiB for 64 MiB .nkt capsule / CHIRP uploads
			case (strings.HasPrefix(p, "/v1/repos/") || strings.HasPrefix(p, "/v1/memories/")) && strings.HasSuffix(p, "/commit"):
				maxBytes = 12 << 20 // matches handleRepoCommit 12 MiB JSON+base64 ceiling
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) withProtocolVersionGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Nektar-Server-Version", buildinfo.CleanVersion())
		w.Header().Set("X-Nektar-Protocol-Version", fmt.Sprintf("%d", buildinfo.APIProtocolVersion))
		if raw := strings.TrimSpace(r.Header.Get("X-Nektar-Protocol-Version")); raw != "" {
			var clientProto int
			if _, err := fmt.Sscanf(raw, "%d", &clientProto); err == nil && clientProto > 0 && clientProto < buildinfo.MinSupportedAPIVersion {
				writeJSON(w, http.StatusUpgradeRequired, map[string]any{
					"error":               "upgrade_required",
					"serverVersion":       buildinfo.CleanVersion(),
					"protocolVersion":     buildinfo.APIProtocolVersion,
					"minSupportedVersion": buildinfo.MinSupportedAPIVersion,
					"hint":                "Client protocol version is older than minSupportedVersion — upgrade via `nektar upgrade`.",
				})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *App) registerDiscoveryAndToolRoutes(mux *http.ServeMux) {
	a.registerAppManifestRoutes(mux)
	healthHandler := func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                  true,
			"status":              "ok",
			"version":             buildinfo.CleanVersion(),
			"commit":              buildinfo.Commit,
			"protocolVersion":     buildinfo.APIProtocolVersion,
			"minSupportedVersion": buildinfo.MinSupportedAPIVersion,
			"wireVersion":         buildinfo.MarketWireVersion,
			"network":             a.mem.Chain().Network(),
			"marketEnabled":       a.MarketEnabled(),
		})
	}
	mux.HandleFunc("GET /v1/health", healthHandler)
	mux.HandleFunc("GET /healthz", healthHandler)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
	mux.Handle("GET /v1/status", a.withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st := BuildStatus(r.Context(), a.mem, a.mkt)
		st["marketEnabled"] = a.MarketEnabled()
		writeJSON(w, http.StatusOK, st)
	})))
	mux.HandleFunc("GET /.well-known/nektar", a.handleWellKnownNektar)
	mux.HandleFunc("POST /.well-known/auth", a.handleBRC104Handshake)
	mux.HandleFunc("GET /.well-known/nektar/operator", func(w http.ResponseWriter, r *http.Request) {
		if a.denyList != nil {
			a.denyList.ServeOperatorInfo(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"httpStatus": http.StatusUnavailableForLegalReasons})
	})
	mux.HandleFunc("GET /.well-known/agent.json", a.handleAgentCard)
	mux.Handle("POST /a2a", a.withAuth(http.HandlerFunc(a.handleA2A)))
	mux.HandleFunc("GET /card", a.handlePublicCard)
	mux.Handle("GET /v1/tools", a.withAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"profile": a.toolbox.Profile(), "tools": a.toolbox.ListTools()})
	})))
	mux.Handle("POST /v1/tools/{name}", a.withAuth(http.HandlerFunc(a.handleToolCall)))
}

func (a *App) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	netName := "memory"
	dataDir := strings.TrimSpace(a.cfg.DataDir)
	if a.mem != nil && a.mem.Chain() != nil {
		netName = a.mem.Chain().Network()
		if dataDir == "" {
			dataDir = a.mem.Chain().DataDir()
		}
	}
	if dataDir != "" {
		if err := core.CheckDiskCircuitBreaker(dataDir, 512<<20, 0); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"ok":      false,
				"status":  "degraded",
				"reason":  "disk_space_low",
				"network": netName,
				"detail":  err.Error(),
			})
			return
		}
	}
	var tipHeight uint32
	var tipAgeSec int64
	if a.mem != nil && a.mem.Chain() != nil && a.mem.Chain().WitnessedTracker() != nil {
		if age, h, ok := a.mem.Chain().WitnessedTracker().LatestHeaderAge(); ok {
			tipHeight = h
			tipAgeSec = int64(age.Seconds())
			if (netName == "main" || netName == "testnet") && age > 2*time.Hour {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"ok":           false,
					"status":       "degraded",
					"reason":       "spv_headers_stale",
					"network":      netName,
					"tipHeight":    tipHeight,
					"headerAgeSec": tipAgeSec,
				})
				return
			}
		}
	}
	var arcHealthy, arcOpen int
	if a.mem != nil && a.mem.Chain() != nil {
		for _, ep := range a.mem.Chain().BroadcasterHealth() {
			if ep.BreakerState == "open" {
				arcOpen++
			} else if !ep.Degraded {
				arcHealthy++
			}
		}
	}
	a.evMu.Lock()
	sseClients := len(a.evSubs)
	a.evMu.Unlock()
	a.feedMu.Lock()
	feedClients := a.feedSubCount
	a.feedMu.Unlock()

	resp := map[string]any{
		"ok":                true,
		"status":            "ready",
		"version":           buildinfo.CleanVersion(),
		"network":           netName,
		"workflowsAttached": a.workflowClient() != nil && a.isWorkflowAlive(),
		"tipHeight":         tipHeight,
		"spvHeaderAgeSec":   tipAgeSec,
		"arcHealthy":        arcHealthy,
		"arcOpenBreakers":   arcOpen,
		"sseClients":        sseClients + feedClients,
		"sponsor":           a.SponsorStatusSnapshot(),
	}
	if a.cfg.Hub != nil {
		lastSync, lagSec, syncErrs, peerCnt := a.cfg.Hub.GASPSyncMetrics()
		resp["hubReady"] = a.cfg.Hub.Ready()
		resp["overlayBackend"] = a.cfg.Hub.OverlayBackend()
		resp["gaspPeers"] = peerCnt
		resp["gaspLastSyncUnix"] = lastSync
		resp["gaspLagSeconds"] = int64(lagSec)
		resp["gaspSyncErrors"] = syncErrs
		if !a.cfg.Hub.Ready() {
			resp["ok"] = false
			resp["status"] = "starting"
			writeJSON(w, http.StatusServiceUnavailable, resp)
			return
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleWellKnownNektar(w http.ResponseWriter, _ *http.Request) {
	var publicPacks []string
	if a.broker != nil {
		for _, p := range a.broker.AdvertisedPacks() {
			if p.Shard != "" {
				publicPacks = append(publicPacks, p.Shard)
			}
		}
	}
	resp := map[string]any{
		"version":             buildinfo.CleanVersion(),
		"commit":              buildinfo.Commit,
		"protocolVersion":     buildinfo.APIProtocolVersion,
		"minSupportedVersion": buildinfo.MinSupportedAPIVersion,
		"wireVersion":         buildinfo.MarketWireVersion,
		"identityPub":         a.mem.Chain().IdentityPubHex(),
		"network":     a.mem.Chain().Network(),
		"packBase":    "/v1/pack/",
		"verifyBase":  "/v1/verify/",
		"mcp":         "/mcp",
		"a2a":         "/a2a",
		"publicPacks": publicPacks,
		"hosts":       a.disc.ActiveHosts(), //nolint:contextcheck // discovery.ActiveHosts has no context parameter
	}
	if pubURL := strings.TrimRight(strings.TrimSpace(a.cfg.PublicURL), "/"); pubURL != "" && !isLoopbackURL(pubURL) {
		resp["publicUrl"] = pubURL
	}
	if a.cfg.Hub != nil || strings.TrimSpace(a.cfg.OverlayOrigin) != "" {
		resp["overlayOrigin"] = a.resolvedOverlayOrigin("")
		if addr, err := a.mem.Chain().FundAddress(); err == nil && addr != "" {
			resp["fundAddress"] = addr
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) registerMemoryRESTRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/remember", a.withAuth(a.withPaywall("remember", http.HandlerFunc(a.handleRemember))))
	mux.Handle("POST /v1/recall", a.withAuth(a.withPaywall("recall", http.HandlerFunc(a.handleRecall))))
	mux.Handle("POST /v1/answer", a.withAuth(a.withPaywall("groundedAnswer", http.HandlerFunc(a.handleAnswer))))
	mux.Handle("POST /v1/playground/ask", a.withAuth(http.HandlerFunc(a.handlePlaygroundAsk)))
	mux.Handle("POST /v1/anchor/policy", a.withOperatorAuth(http.HandlerFunc(a.handleAnchorPolicy)))
	mux.Handle("GET /v1/lineage/{shard}/{seq}", a.withAuth(http.HandlerFunc(a.handleLineage)))
	mux.Handle("GET /v1/verify", a.withBRC104Optional(http.HandlerFunc(a.handleVerifyReceipt)))
	mux.Handle("POST /v1/verify", a.withBRC104Optional(http.HandlerFunc(a.handleVerifyReceipt)))
	mux.HandleFunc("POST /v1/verify/bundle", a.handleVerifyAuditBundle)
	mux.HandleFunc("OPTIONS /v1/verify/bundle", a.handleVerifyAuditBundle)
	mux.Handle("GET /v1/verify/{token}", a.withBRC104Optional(http.HandlerFunc(a.handleVerifyReceipt)))
	mux.HandleFunc("OPTIONS /v1/verify/{token}", a.handleVerifyReceipt)
	mux.HandleFunc("GET /v1/widgets/provenance.js", a.handleProvenanceEmbedJS)
	mux.HandleFunc("HEAD /v1/widgets/provenance.js", a.handleProvenanceEmbedJS)
	mux.HandleFunc("OPTIONS /v1/widgets/provenance.js", a.handleProvenanceEmbedJS)
	mux.HandleFunc("GET /v1/zkproof/{commit}", a.handleGetZKProof)
	mux.Handle("POST /v1/zk/policy", a.withOperatorAuth(http.HandlerFunc(a.handleZKPolicy)))
}

func (a *App) registerMarketAndAutonomyRoutes(mux *http.ServeMux) {
	mux.Handle("POST /v1/market/purchase", a.withBRC104Optional(http.HandlerFunc(a.handleMarketPurchase)))
	mux.Handle("POST /v1/market/direct-quote", a.withBRC104Optional(http.HandlerFunc(a.handleMarketDirectQuote)))
	mux.Handle("POST /v1/credits/open", a.withBRC104Optional(http.HandlerFunc(a.handleOpenCreditTab)))
	mux.Handle("POST /v1/market/receipt-countersig", a.withBRC104Optional(http.HandlerFunc(a.handleMarketReceiptCountersig)))
	mux.Handle("POST /v1/market/query", a.withBRC104Optional(http.HandlerFunc(a.handleMarketQuery)))
	mux.Handle("POST /v1/market/subscriptions", a.withBRC104Optional(http.HandlerFunc(a.handleMarketSubscribe)))
	mux.HandleFunc("POST /v1/market/feeds/{shard}/ticket", a.handleMarketFeedTicket)
	mux.HandleFunc("GET /v1/market/feeds/{shard}", a.handleMarketFeedSSE)
	mux.HandleFunc("GET /v1/market/ticker", a.handleMarketTicker)
	mux.Handle("POST /v1/market/acquire", a.withOperatorAuth(http.HandlerFunc(a.handleMarketAcquire)))
	mux.Handle("POST /v1/market/probe-query", a.withOperatorAuth(http.HandlerFunc(a.handleMarketProbeQuery)))
	mux.Handle("POST /v1/market/deals/{dealId}/rate", a.withOperatorAuth(http.HandlerFunc(a.handleMarketRateDeal)))
	mux.Handle("POST /v1/market/sellers/mute", a.withOperatorAuth(http.HandlerFunc(a.handleMarketMuteSeller)))
	mux.Handle("DELETE /v1/market/sellers/mute/{pub}", a.withOperatorAuth(http.HandlerFunc(a.handleMarketUnmuteSeller)))
	mux.Handle("GET /v1/market/listings/{shard}/suggest-preview", a.withAuth(http.HandlerFunc(a.handleSuggestListingPreview)))
	mux.Handle("POST /v1/market/claim-preview", a.withOperatorAuth(http.HandlerFunc(a.handleClaimPreview)))
	mux.Handle("POST /v1/hubs", a.withOperatorAuth(http.HandlerFunc(a.handleJoinHost)))
	mux.Handle("DELETE /v1/hubs", a.withOperatorAuth(http.HandlerFunc(a.handleLeaveHost)))
	mux.HandleFunc("POST /v1/faucet", a.handlePublicFaucet)
	mux.Handle("POST /v1/postage/sponsor", a.withBRC104Optional(http.HandlerFunc(a.handlePostageSponsor)))
	mux.Handle("GET /v1/policies", a.withOperatorAuth(http.HandlerFunc(a.handleListPolicies)))
	mux.Handle("GET /v1/policies/active", a.withAuth(http.HandlerFunc(a.handleActivePolicy)))
	mux.Handle("POST /v1/policies", a.withOperatorAuth(http.HandlerFunc(a.handlePolicyPreset)))
	mux.Handle("DELETE /v1/policies/{id}", a.withOperatorAuth(http.HandlerFunc(a.handleRevokePolicy)))
	mux.Handle("POST /v1/auth/pair-code", a.withOperatorAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code, err := a.CreatePairCode()
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrPairCodeCapacityReached) {
				status = http.StatusTooManyRequests
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"code": code, "authRequired": a.authConfigured()})
	})))
	mux.Handle("POST /v1/automation/kill", a.withOperatorAuth(http.HandlerFunc(a.handleAutomationKill)))
	mux.Handle("POST /v1/autonomy/backup", a.withOperatorAuth(http.HandlerFunc(a.handleAutonomyBackup)))
	mux.Handle("POST /v1/autonomy/reset", a.withOperatorAuth(http.HandlerFunc(a.handleAutonomyReset)))
	mux.Handle("DELETE /v1/market/listings/{shard}", a.withOperatorAuth(http.HandlerFunc(a.handleDeleteSellListing)))
	mux.Handle("PATCH /v1/market/listings/{shard}", a.withOperatorAuth(http.HandlerFunc(a.handlePatchSellListing)))
	mux.Handle("POST /v1/automation/approvals/{id}", a.withOperatorAuth(http.HandlerFunc(a.handleApprovalDecision)))
	mux.Handle("POST /v1/market/standing", a.withOperatorAuth(http.HandlerFunc(a.handleCreateStandingOrder)))
	mux.Handle("GET /v1/market/standing", a.withAuth(http.HandlerFunc(a.handleListStandingOrders)))
	mux.Handle("POST /v1/market/standing/{id}/steer", a.withOperatorAuth(http.HandlerFunc(a.handleSteerStandingOrder)))
	mux.Handle("DELETE /v1/market/standing/{id}", a.withOperatorAuth(http.HandlerFunc(a.handleCancelStandingOrder)))
	mux.Handle("POST /v1/runtime/invocations/{id}/resume", a.withOperatorAuth(http.HandlerFunc(a.handleResumeInvocation)))
	mux.Handle("POST /v1/runtime/invocations/{id}/restart", a.withOperatorAuth(http.HandlerFunc(a.handleRestartInvocation)))
	mux.Handle("DELETE /v1/runtime/invocations/{id}", a.withOperatorAuth(http.HandlerFunc(a.handleKillInvocation)))
}

func (a *App) handleListPolicies(w http.ResponseWriter, _ *http.Request) {
	list, err := a.mem.DB().ListOperatorPolicies() //nolint:contextcheck // store.DB.ListOperatorPolicies has no context parameter
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": list})
}

func (a *App) handleRevokePolicy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "policy id required"})
		return
	}
	if err := a.mem.DB().RevokeOperatorPolicy(id); err != nil { //nolint:contextcheck // store.DB.RevokeOperatorPolicy has no context parameter
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := market.SyncPolicyFromDB(a.mem.DB(), a.mkt.Policy()); err != nil { //nolint:contextcheck // market.SyncPolicyFromDB has no context parameter
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "sync policy after revoke: " + err.Error()})
		return
	}
	a.BroadcastDashboardEvent("policy_revoked")
	writeJSON(w, http.StatusOK, map[string]any{"revoked": id})
}

func (a *App) handleAutomationKill(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := a.mkt.Policy().SetKillSwitchChecked(in.Enabled); err != nil { //nolint:contextcheck // market.Policy.SetKillSwitchChecked has no context parameter
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "persist kill switch: " + err.Error()})
		return
	}
	a.BroadcastDashboardEvent("kill_switch")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "killSwitch": in.Enabled})
}

func (a *App) handleAutonomyBackup(w http.ResponseWriter, r *http.Request) {
	if a.backupMgr == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "backup sink not configured (set NEKTAR_BACKUP_DIR or NEKTAR_BACKUP_BSTORE_URL)"})
		return
	}
	res, err := a.backupMgr.BackupNow(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("backup_completed")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res, "status": a.backupMgr.Status()})
}

func (a *App) handleAutonomyReset(w http.ResponseWriter, _ *http.Request) {
	if a.watchdog != nil {
		a.watchdog.ManualReset()
	}
	a.BroadcastDashboardEvent("autonomy_reset")
	resp := map[string]any{"ok": true}
	if a.watchdog != nil {
		resp["watchdog"] = a.watchdog.Status()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *App) handleDeleteSellListing(w http.ResponseWriter, r *http.Request) {
	shard := strings.TrimSpace(r.PathValue("shard"))
	if shard == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "shard required"})
		return
	}
	// Deactivate before retiring so RetireSellListing -> AnnounceSelf sees the listing as
	// inactive (preserving domains for RetirementAd) and does not re-publish a fresh catalog offer.
	_ = a.mem.DB().SetSellListingActive(shard, false) //nolint:contextcheck // store.DB.SetSellListingActive has no context parameter
	retiredOffers := 0
	if a.broker != nil {
		retiredOffers = a.broker.RetireSellListing(r.Context(), shard)
	}
	if err := a.mem.DB().DeleteSellListing(shard); err != nil { //nolint:contextcheck // store.DB.DeleteSellListing has no context parameter
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	a.BroadcastDashboardEvent("listing_deleted")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": shard, "retiredOffers": retiredOffers})
}

func (a *App) handlePatchSellListing(w http.ResponseWriter, r *http.Request) {
	shard := strings.TrimSpace(r.PathValue("shard"))
	var in struct {
		Active         *bool    `json:"active,omitempty"`
		PriceSats      *uint64  `json:"priceSats,omitempty"`
		QueryPriceSats *uint64  `json:"queryPriceSats,omitempty"`
		UsageRights    *string  `json:"usageRights,omitempty"`
		FreshnessClass *string  `json:"freshnessClass,omitempty"`
		Domains        []string `json:"domains,omitempty"`
		Description    *string  `json:"description,omitempty"`
		PreviewSample  *string  `json:"previewSample,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	hasRichFields := in.PriceSats != nil || in.QueryPriceSats != nil || in.UsageRights != nil ||
		in.FreshnessClass != nil || len(in.Domains) > 0 || in.Description != nil || in.PreviewSample != nil
	if !hasRichFields {
		active := in.Active != nil && *in.Active
		if err := a.mem.DB().SetSellListingActive(shard, active); err != nil { //nolint:contextcheck // store.DB.SetSellListingActive has no context parameter
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if a.broker != nil {
			if active {
				a.broker.SyncCatalogOffer(r.Context(), shard)
			} else {
				a.broker.RetireSellListing(r.Context(), shard)
			}
		}
		a.triggerAsyncAnnounce()
		a.BroadcastDashboardEvent("listing_updated")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shard": shard, "active": active})
		return
	}
	cur, err := a.mem.DB().GetSellListing(shard) //nolint:contextcheck // store.DB.GetSellListing has no context parameter
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if cur == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "listing not found"})
		return
	}
	if in.Active != nil {
		cur.Active = *in.Active
	}
	if in.PriceSats != nil && *in.PriceSats > 0 {
		cur.PriceSats = *in.PriceSats
	}
	if in.QueryPriceSats != nil {
		cur.QueryPriceSats = *in.QueryPriceSats
	}
	if in.UsageRights != nil && strings.TrimSpace(*in.UsageRights) != "" {
		cur.UsageRights = canonicalizeSellUsageRights(*in.UsageRights)
	}
	if in.FreshnessClass != nil && strings.TrimSpace(*in.FreshnessClass) != "" {
		cur.FreshnessClass = canonicalizeSellFreshness(*in.FreshnessClass)
	}
	if len(in.Domains) > 0 {
		cur.Domains = normalizeCapsuleDomains(in.Domains, "")
	}
	if in.Description != nil {
		cleanDesc, sErr := market.SanitizePublicListingText(*in.Description, market.MaxPublicPreviewChars)
		if sErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": sErr.Error()})
			return
		}
		cur.Description = cleanDesc
	}
	if in.PreviewSample != nil {
		cleanPrev, sErr := market.SanitizePublicListingText(*in.PreviewSample, market.MaxPublicPreviewChars)
		if sErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": sErr.Error()})
			return
		}
		cur.PreviewSample = cleanPrev
	}
	if err := a.mem.DB().SaveSellListing(*cur); err != nil { //nolint:contextcheck // store.DB.SaveSellListing has no context parameter
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if a.broker != nil {
		if cur.Active {
			a.broker.SyncCatalogOffer(r.Context(), shard)
		} else {
			a.broker.RetireSellListing(r.Context(), shard)
		}
	}
	a.triggerAsyncAnnounce()
	a.BroadcastDashboardEvent("listing_updated")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "shard": shard, "active": cur.Active, "listing": cur})
}

func (a *App) registerDashboardUIRoutes(mux *http.ServeMux) {
	mux.Handle("GET /state", a.withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, a.BuildDashboardState(r.Context(), requestBaseURL(r)))
	})))
	mux.Handle("GET /v1/feed", a.withAuth(http.HandlerFunc(a.handleDashboardFeed)))
	mux.Handle("GET /v1/memory-fragment", a.withAuth(http.HandlerFunc(a.handleDashboardFragment)))
	mux.Handle("GET /v1/memory-backlinks", a.withAuth(http.HandlerFunc(a.handleDashboardBacklinks)))
	mux.Handle("GET /events", a.withAuth(http.HandlerFunc(a.handleDashboardSSE)))

	serveUI := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		uiSub, err := fs.Sub(uiDistFS, "ui_dist")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		p := r.URL.Path
		if isDashboardSPARoute(p) {
			serveEmbeddedIndex(w, uiSub)
			return
		}
		http.FileServer(http.FS(uiSub)).ServeHTTP(w, r)
	}
	mux.HandleFunc("GET /assets/", serveUI)
	mux.HandleFunc("HEAD /assets/", serveUI)
	mux.HandleFunc("GET /{$}", serveUI)
	mux.HandleFunc("GET /index.html", serveUI)
	mux.HandleFunc("GET /memories", serveUI)
	mux.HandleFunc("GET /playground", serveUI)
	mux.HandleFunc("GET /market", serveUI)
	mux.HandleFunc("GET /telemetry", serveUI)
	mux.HandleFunc("GET /m", serveUI)
	mux.HandleFunc("GET /m/", serveUI)
	mux.HandleFunc("GET /verify/", serveUI)
}

func isDashboardSPARoute(p string) bool {
	if p == "/" || p == "/memories" || p == "/playground" || p == "/market" || p == "/telemetry" || p == "/m" {
		return true
	}
	return strings.HasPrefix(p, "/m/") || strings.HasPrefix(p, "/verify/")
}
