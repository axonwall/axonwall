package engine

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

func (s *UkiAPIServer) registerVaultRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/vault/status", onlyMethod(http.MethodGet, s.handleVaultStatus))
	mux.HandleFunc("/api/v1/vault/policy", s.withVault("", s.handleVaultPolicy))
	mux.HandleFunc("/api/v1/vault/objects", s.withVault("", s.handleVaultObjects))
	mux.HandleFunc("/api/v1/vault/objects/chunk", s.withVault(http.MethodGet, s.handleVaultObjectChunk))
	mux.HandleFunc("/api/v1/vault/upload/init", s.withVault(http.MethodPost, s.handleVaultUploadInit))
	mux.HandleFunc("/api/v1/vault/upload/chunk", s.withVault(http.MethodPut, s.handleVaultUploadChunk))
	mux.HandleFunc("/api/v1/vault/upload/complete", s.withVault(http.MethodPost, s.handleVaultUploadComplete))
	mux.HandleFunc("/api/v1/vault/upload/abort", onlyMethod(http.MethodPost, s.handleVaultUploadAbort))
	mux.HandleFunc("/api/v1/vault/prune", s.withVault(http.MethodPost, s.handleVaultPrune))
	mux.HandleFunc("/api/v1/vault/witness", s.withVault("", s.handleVaultWitness))
}

func (s *UkiAPIServer) withVault(method string, fn func(http.ResponseWriter, *http.Request, *EdgeVaultEngine)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if method != "" && r.Method != method {
			writeMethodNotAllowed(w)
			return
		}
		if s.deps.Vault == nil {
			writeError(w, http.StatusServiceUnavailable, ErrVaultUnavailable.Error())
			return
		}
		fn(w, r, s.deps.Vault)
	}
}

func vaultErrStatus(err error) int {
	switch {
	case errors.Is(err, ErrVaultUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrVaultDisabled), errors.Is(err, ErrVaultTierDisabled):
		return http.StatusForbidden
	case errors.Is(err, ErrVaultBulkPaused):
		return http.StatusTooManyRequests
	case errors.Is(err, ErrVaultQuotaExceeded):
		return http.StatusInsufficientStorage
	case errors.Is(err, ErrVaultNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrVaultConflict):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

func writeVaultErr(w http.ResponseWriter, err error) {
	writeError(w, vaultErrStatus(err), err.Error())
}

func decodeVaultJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := readJSON(r, dst); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func decodeBase64Payload(w http.ResponseWriter, encoded string) ([]byte, bool) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid dataBase64")
		return nil, false
	}
	return raw, true
}

func (s *UkiAPIServer) handleVaultStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.deps.Vault.Status())
}

func (s *UkiAPIServer) handleVaultPolicy(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"policy": v.Policy()})
	case http.MethodPut:
		var pol EdgeVaultPolicy
		if !decodeVaultJSON(w, r, &pol) {
			return
		}
		if err := v.ApplyPolicy(pol); err != nil {
			writeVaultErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "policy": v.Policy()})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *UkiAPIServer) handleVaultObjects(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	switch r.Method {
	case http.MethodGet:
		tier := strings.TrimSpace(r.URL.Query().Get("tier"))
		streamKey := strings.TrimSpace(r.URL.Query().Get("streamKey"))
		writeJSON(w, http.StatusOK, map[string]any{"objects": v.ListObjects(tier, streamKey)})
	case http.MethodPut:
		var req struct {
			VaultUploadInitRequest
			DataBase64 string `json:"dataBase64"`
		}
		if !decodeVaultJSON(w, r, &req) {
			return
		}
		raw, ok := decodeBase64Payload(w, req.DataBase64)
		if !ok {
			return
		}
		req.TotalBytes = uint64(len(raw))
		uplID, _, err := v.InitUpload(req.VaultUploadInitRequest)
		if err != nil {
			writeVaultErr(w, err)
			return
		}
		if _, err := v.WriteChunk(uplID, 0, raw); err != nil {
			v.AbortUpload(uplID)
			writeVaultErr(w, err)
			return
		}
		meta, err := v.CompleteUpload(uplID, req.SignatureHex)
		if err != nil {
			writeVaultErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "object": meta})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			writeError(w, http.StatusBadRequest, "missing id query parameter")
			return
		}
		if err := v.DeleteObject(id); err != nil {
			writeVaultErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "deletedId": id})
	default:
		writeMethodNotAllowed(w)
	}
}

func (s *UkiAPIServer) handleVaultObjectChunk(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
	length, _ := strconv.ParseInt(r.URL.Query().Get("length"), 10, 64)
	if length <= 0 || length > EdgeVaultMaxChunkBytes {
		length = EdgeVaultMaxChunkBytes
	}
	meta, data, eof, err := v.ReadObjectChunk(id, offset, length)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":               meta.ID,
		"tier":             meta.Tier,
		"streamKey":        meta.StreamKey,
		"generation":       meta.Generation,
		"encryption":       meta.Encryption,
		"nonceHex":         meta.NonceHex,
		"signatureHex":     meta.SignatureHex,
		"ciphertextSha256": meta.CiphertextSHA256,
		"offset":           offset,
		"length":           len(data),
		"totalBytes":       meta.SizeBytes,
		"eof":              eof,
		"dataBase64":       base64.StdEncoding.EncodeToString(data),
	})
}

func (s *UkiAPIServer) handleVaultUploadInit(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	var req VaultUploadInitRequest
	if !decodeVaultJSON(w, r, &req) {
		return
	}
	uplID, off, err := v.InitUpload(req)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"uploadId": uplID, "extentOffset": off, "maxChunkBytes": EdgeVaultMaxChunkBytes})
}

func (s *UkiAPIServer) handleVaultUploadChunk(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	var req struct {
		UploadID   string `json:"uploadId"`
		Offset     uint64 `json:"offset"`
		DataBase64 string `json:"dataBase64"`
	}
	if !decodeVaultJSON(w, r, &req) {
		return
	}
	raw, ok := decodeBase64Payload(w, req.DataBase64)
	if !ok {
		return
	}
	written, err := v.WriteChunk(req.UploadID, req.Offset, raw)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"uploadId": req.UploadID, "writtenBytes": written})
}

func (s *UkiAPIServer) handleVaultUploadComplete(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	var req struct {
		UploadID     string `json:"uploadId"`
		SignatureHex string `json:"signatureHex,omitempty"`
	}
	if !decodeVaultJSON(w, r, &req) {
		return
	}
	meta, err := v.CompleteUpload(req.UploadID, req.SignatureHex)
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "object": meta})
}

func (s *UkiAPIServer) handleVaultUploadAbort(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UploadID string `json:"uploadId"`
	}
	_ = readJSON(r, &req)
	if req.UploadID != "" {
		s.deps.Vault.AbortUpload(req.UploadID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *UkiAPIServer) handleVaultPrune(w http.ResponseWriter, _ *http.Request, v *EdgeVaultEngine) {
	pruned, freed, err := v.PruneNow()
	if err != nil {
		writeVaultErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "prunedObjects": pruned, "freedBytes": freed})
}

func (s *UkiAPIServer) handleVaultWitness(w http.ResponseWriter, r *http.Request, v *EdgeVaultEngine) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"witness": v.Status().Witness})
	case http.MethodPost:
		var req struct {
			ExpectedEpoch uint64                 `json:"expectedEpoch"`
			Witness       EdgeVaultWitnessRecord `json:"witness"`
		}
		if !decodeVaultJSON(w, r, &req) {
			return
		}
		updated, err := v.CompareAndSwapWitness(req.ExpectedEpoch, req.Witness)
		if err != nil {
			writeJSON(w, vaultErrStatus(err), map[string]any{"error": err.Error(), "witness": updated})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": true, "witness": updated})
	default:
		writeMethodNotAllowed(w)
	}
}
