package server

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
)

func (a *App) registerSecretVaultRoutes(mux *http.ServeMux) {
	mux.Handle("PUT /v1/secrets/{vault}/{name...}", a.withOperatorAuth(http.HandlerFunc(a.handlePutSecret)))
	mux.Handle("GET /v1/secrets/{vault}/{name...}", a.withOperatorAuth(http.HandlerFunc(a.handleGetSecretMeta)))
	// HashiCorp Vault KV v2 shape matching LightBSV `bsecret serve` (`/v1/<mount>/data/<name>`), operator-gated.
	mux.Handle("GET /v1/vault/{mount}/data/{name...}", a.withOperatorAuth(http.HandlerFunc(a.handleGetSecretKV2)))
}

func (a *App) handlePutSecret(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil || a.mem.DB() == nil || a.mem.Chain() == nil || a.mem.Chain().BRC100Wallet() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "bsecret vault unavailable"})
		return
	}
	vaultName := strings.TrimSpace(r.PathValue("vault"))
	secretName := strings.TrimSpace(r.PathValue("name"))
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	defer clear(rawBody)

	var secretBytes []byte
	var jsonReq struct {
		Value       string `json:"value"`
		ValueBase64 string `json:"valueBase64"`
	}
	if len(rawBody) > 0 && rawBody[0] == '{' && json.Unmarshal(rawBody, &jsonReq) == nil && (jsonReq.Value != "" || jsonReq.ValueBase64 != "") {
		if jsonReq.ValueBase64 != "" {
			decoded, dErr := base64.StdEncoding.DecodeString(jsonReq.ValueBase64)
			if dErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid valueBase64"})
				return
			}
			secretBytes = decoded
		} else {
			secretBytes = []byte(jsonReq.Value)
		}
	} else {
		secretBytes = append([]byte(nil), rawBody...)
	}
	defer core.ZeroBytes(secretBytes)
	if len(secretBytes) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty secret value"})
		return
	}

	_, orgBytes, err := core.ParseStrictCompressedPubKey(a.mem.Chain().IdentityPubHex())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rec, err := bstack.PutBsecretVaultSecret(r.Context(), a.mem.DB(), a.mem.Chain().BRC100Wallet(), orgBytes, vaultName, secretName, secretBytes)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	cid, _ := rec.ContentID()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"uri":        "bsecret://" + strings.ToLower(vaultName) + "/" + secretName,
		"crypt":      rec.Crypt,
		"vaultId":    hex.EncodeToString(rec.Vault[:]),
		"secretId":   hex.EncodeToString(rec.ID[:]),
		"version":    rec.Version,
		"contentId":  hex.EncodeToString(cid[:]),
		"commitment": hex.EncodeToString(rec.Commitment[:]),
	})
}

func (a *App) handleGetSecretMeta(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil || a.mem.DB() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "bsecret vault unavailable"})
		return
	}
	vaultName := strings.ToLower(strings.TrimSpace(r.PathValue("vault")))
	secretName := strings.TrimSpace(r.PathValue("name"))
	rawB64, ok, err := a.mem.DB().GetKV("bsecret_rec:" + vaultName + ":" + secretName)
	if err != nil || !ok || rawB64 == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "secret not found"})
		return
	}
	rawBytes, dErr := base64.StdEncoding.DecodeString(rawB64)
	if dErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": dErr.Error()})
		return
	}
	rec, rErr := bstack.DecodeBsecretRecord(rawBytes)
	if rErr != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": rErr.Error()})
		return
	}
	cid, _ := rec.ContentID()
	writeJSON(w, http.StatusOK, map[string]any{
		"uri":        "bsecret://" + vaultName + "/" + secretName,
		"crypt":      rec.Crypt,
		"vaultId":    hex.EncodeToString(rec.Vault[:]),
		"secretId":   hex.EncodeToString(rec.ID[:]),
		"version":    rec.Version,
		"epoch":      rec.Epoch,
		"contentId":  hex.EncodeToString(cid[:]),
		"commitment": hex.EncodeToString(rec.Commitment[:]),
		"length":     rec.Length,
		"created":    rec.Created,
	})
}

func (a *App) handleGetSecretKV2(w http.ResponseWriter, r *http.Request) {
	if a.mem == nil || a.mem.DB() == nil || a.mem.Chain() == nil || a.mem.Chain().BRC100Wallet() == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "bsecret vault unavailable"})
		return
	}
	mount := strings.ToLower(strings.TrimSpace(r.PathValue("mount")))
	name := strings.TrimSpace(r.PathValue("name"))
	uri := "bsecret://" + mount + "/" + name
	val, err := bstack.ResolveBsecretURI(r.Context(), a.mem.DB(), a.mem.Chain().BRC100Wallet(), a.cfg.HTTPClient, uri)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	defer core.ZeroBytes(val)
	dataObj := map[string]any{
		"value_base64": base64.StdEncoding.EncodeToString(val),
	}
	if utf8.Valid(val) {
		dataObj["value"] = string(val)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"data": dataObj,
			"metadata": map[string]any{
				"standing": "current",
				"uri":      uri,
			},
		},
	})
}
