package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/audio"
	"github.com/iaia/telegramgw/internal/registry"
)

func (s *Server) requireVoiceUser(w http.ResponseWriter, r *http.Request, mutate bool) (registry.AdminCredential, bool) {
	credential, ok := s.requireUser(w, r, mutate)
	if ok && !credential.Access.CanUseVoice {
		forbidden(w)
		return registry.AdminCredential{}, false
	}
	return credential, ok
}

func (s *Server) liveVoiceSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if _, ok := s.requireVoiceUser(w, r, false); !ok {
			return
		}
	case http.MethodPost:
		if _, ok := s.requireFreshAuth(w, r); !ok {
			return
		}
	default:
		method(w)
		return
	}
	if !s.requireLiveVoice(w) {
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.liveVoice.Settings())
		return
	}
	var update audio.LiveSettingsUpdate
	if !decode(w, r, &update) {
		return
	}
	settings, err := s.liveVoice.Update(r.Context(), update)
	if err != nil {
		liveVoiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) liveVoiceModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		method(w)
		return
	}
	if _, ok := s.requireAuth(w, r, true); !ok || !s.requireLiveVoice(w) {
		return
	}
	var input struct {
		APIKey string `json:"api_key"`
	}
	if !decode(w, r, &input) {
		return
	}
	models, err := s.liveVoice.Models(r.Context(), input.APIKey)
	if err != nil {
		liveVoiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, models)
}

func (s *Server) liveVoiceCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		method(w)
		return
	}
	credential, ok := s.requireVoiceUser(w, r, true)
	if !ok || !s.requireLiveVoice(w) {
		return
	}
	var input struct {
		SessionID uuid.UUID `json:"session_id"`
		SDP       string    `json:"sdp"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.SessionID == uuid.Nil || len(input.SDP) > 64<<10 || !strings.HasPrefix(input.SDP, "v=0") {
		bad(w)
		return
	}
	if !visibleSession(w, r, credential.Access, input.SessionID.String()) {
		return
	}
	if !s.liveVoice.Settings().Enabled {
		liveVoiceError(w, audio.ErrLiveDisabled)
		return
	}
	if !s.liveVoiceSessionAvailable(w, r, input.SessionID) {
		return
	}
	owner := sha256.Sum256(credential.UserHandle)
	safetyID := hex.EncodeToString(owner[:])
	if !s.liveVoiceCalls.Allow(safetyID, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "Too many call attempts. Wait a minute and try again."})
		return
	}
	call, err := s.liveVoice.Start(r.Context(), input.SDP, safetyID)
	if err != nil {
		liveVoiceError(w, err)
		return
	}
	if _, ok := s.requireVoiceUser(w, r, false); !ok {
		return
	}
	writeJSON(w, http.StatusCreated, call)
}

func (s *Server) liveVoiceCodingPrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		method(w)
		return
	}
	credential, ok := s.requireVoiceUser(w, r, true)
	if !ok || !s.requireLiveVoice(w) {
		return
	}
	var input struct {
		SessionID uuid.UUID `json:"session_id"`
		audio.LiveLanguageRequest
	}
	if !decode(w, r, &input) {
		return
	}
	if input.SessionID == uuid.Nil {
		bad(w)
		return
	}
	if !visibleSession(w, r, credential.Access, input.SessionID.String()) || !s.liveVoiceSessionAvailable(w, r, input.SessionID) {
		return
	}
	owner := sha256.Sum256(credential.UserHandle)
	safetyID := hex.EncodeToString(owner[:])
	if !s.liveVoicePrompts.Allow(safetyID, time.Now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"message": "Too many voice requests. Wait a minute and try again."})
		return
	}
	prompt, err := s.liveVoice.MatchCodingLanguage(r.Context(), input.LiveLanguageRequest, safetyID)
	if err != nil && !errors.Is(err, audio.ErrLiveLanguageUnclear) {
		liveVoiceError(w, err)
		return
	}
	if _, ok := s.requireVoiceUser(w, r, false); !ok {
		return
	}
	if errors.Is(err, audio.ErrLiveLanguageUnclear) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "language_confirmation_required"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"prompt": prompt})
}

func (s *Server) liveVoiceSessionAvailable(w http.ResponseWriter, r *http.Request, id uuid.UUID) bool {
	inventory, err := s.store.WebUIInventorySnapshot(r.Context())
	if err != nil {
		fail(w, err)
		return false
	}
	for _, session := range inventory.Sessions {
		if session.ID == id.String() {
			return true
		}
	}
	http.NotFound(w, r)
	return false
}

func (s *Server) requireLiveVoice(w http.ResponseWriter) bool {
	if s.liveVoice == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"message": "Live voice is unavailable on this gateway."})
		return false
	}
	return true
}

func liveVoiceError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, audio.ErrLiveDisabled), errors.Is(err, audio.ErrLiveChanged):
		status = http.StatusConflict
	case errors.Is(err, audio.ErrLiveKey), errors.Is(err, audio.ErrLiveModel), errors.Is(err, audio.ErrLiveDelegationModel), errors.Is(err, audio.ErrLiveLanguageInput):
		status = http.StatusBadRequest
	case errors.Is(err, audio.ErrLiveStorage):
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, map[string]string{"message": err.Error()})
}
