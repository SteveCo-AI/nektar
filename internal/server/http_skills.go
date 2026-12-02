package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/tee"
)

// PublicSkillCatalogItem summarizes one active Buyer-TEE WASM skill in `GET /v1/skills/catalog`.
// Plaintext .wasm bytes and encryption keys are NEVER exposed here.
type PublicSkillCatalogItem struct {
	Shard        string         `json:"shard"`
	Name         string         `json:"name"`
	Version      string         `json:"version"`
	CommitHash   string         `json:"commitHash"`
	CallPriceSats uint64        `json:"callPriceSats"`
	SellerPub    string         `json:"sellerPub"`
	BboxOffice   string         `json:"bboxOffice"`
	UnsealURL    string         `json:"unsealUrl"`
	Manifest     any            `json:"manifest"`
	Domains      []string       `json:"domains,omitempty"`
	UpdatedAt    int64          `json:"updatedAt"`
}

func (a *App) registerSkillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/skills/catalog", a.handleSkillsCatalog)
	mux.HandleFunc("POST /v1/skills/unseal", a.handleSkillsUnseal)
}

func (a *App) resolvedSkillBaseURL(r *http.Request) string {
	if pub := strings.TrimRight(strings.TrimSpace(a.cfg.PublicURL), "/"); pub != "" {
		return pub
	}
	if r == nil || strings.TrimSpace(r.Host) == "" {
		return ""
	}
	scheme := "http"
	if isHTTPSRequest(r, a.cfg.PublicURL) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (a *App) sellerDefaultBboxOffice() string {
	if a.broker != nil {
		if off := a.broker.PrimaryBboxOffice(); off != "" {
			return off
		}
	}
	return bstack.NormalizeBboxOffice("nektar")
}

func (a *App) handleSkillsCatalog(w http.ResponseWriter, r *http.Request) {
	entries, err := a.mem.ListPublishedTEESkills()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	base := a.resolvedSkillBaseURL(r)
	unsealURL := "/v1/skills/unseal"
	if base != "" {
		unsealURL = base + "/v1/skills/unseal"
	}
	defOffice := a.sellerDefaultBboxOffice()
	sellerPub := a.sellerMarketPub()
	items := make([]PublicSkillCatalogItem, 0, len(entries))
	for _, e := range entries {
		man := e.Manifest
		if man.SellerBboxOffice == "" {
			man.SellerBboxOffice = defOffice
		}
		if man.SellerPubHex == "" {
			man.SellerPubHex = sellerPub
		}
		items = append(items, PublicSkillCatalogItem{
			Shard:         e.Shard,
			Name:          e.Name,
			Version:       e.Version,
			CommitHash:    e.CommitHash,
			CallPriceSats: man.CallPriceSats,
			SellerPub:     man.SellerPubHex,
			BboxOffice:    man.SellerBboxOffice,
			UnsealURL:     unsealURL,
			Manifest:      man,
			Domains:       e.Domains,
			UpdatedAt:     e.UpdatedAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"skills": items,
		"count":  len(items),
	})
}

func (a *App) handleSkillsUnseal(w http.ResponseWriter, r *http.Request) {
	var req memory.UnsealTEESkillRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": err.Error(),
		})
		return
	}
	if strings.TrimSpace(req.Skill) == "" || strings.TrimSpace(req.EnclavePubHex) == "" || strings.TrimSpace(req.SEVReportB64) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_request",
			"reason": "skill, enclavePubHex, nonce, and sevReportB64 are required",
		})
		return
	}
	resp, err := a.mem.UnsealTEESkillForEnclave(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, tee.ErrAttestationRejected):
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error":  "tee_attestation_rejected",
				"reason": err.Error(),
			})
		case strings.Contains(strings.ToLower(err.Error()), "not found"):
			writeJSON(w, http.StatusNotFound, map[string]string{
				"error":  "skill_not_found",
				"reason": err.Error(),
			})
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "unseal_failed",
				"reason": err.Error(),
			})
		}
		return
	}
	if resp.Manifest.SellerBboxOffice == "" {
		resp.Manifest.SellerBboxOffice = a.sellerDefaultBboxOffice()
	}
	writeJSON(w, http.StatusOK, resp)
}
