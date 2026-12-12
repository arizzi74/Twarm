package admin

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/iaia/telegramgw/internal/registry"
)

func (s *Server) webUsers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		credential, ok := s.requireAuth(w, r, false)
		if !ok {
			return
		}
		users, err := s.store.WebUsers(r.Context())
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"users": users, "current_user_id": credential.Access.ID})
		return
	}
	if _, ok := s.requireFreshAuth(w, r); !ok {
		return
	}
	cookie, _ := r.Cookie(adminCookie)
	var id int64
	if value := r.PathValue("id"); value != "" {
		var err error
		id, err = strconv.ParseInt(value, 10, 64)
		if err != nil || id < 1 {
			bad(w)
			return
		}
	}
	var err error
	var invite registry.WebInvitation
	if id != 0 && r.Method == http.MethodPost {
		var input struct {
			Revision int64 `json:"revision"`
		}
		if !decode(w, r, &input) {
			return
		}
		invite, err = s.store.RenewWebInvitation(r.Context(), cookie.Value, id, input.Revision)
	} else {
		var input registry.WebUserSettings
		if !decode(w, r, &input) {
			return
		}
		if id == 0 {
			invite, err = s.store.CreateWebUser(r.Context(), cookie.Value, input)
		} else {
			err = s.store.UpdateWebUser(r.Context(), cookie.Value, id, input)
		}
	}
	switch {
	case errors.Is(err, registry.ErrWebUserInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "Use a unique name of 1–64 bytes and select available sessions."})
	case errors.Is(err, registry.ErrWebUserConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"message": "The name is in use or the account has changed. Refresh users and try again."})
	case errors.Is(err, registry.ErrWebUserProtected):
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "This account cannot be changed or invited."})
	case errors.Is(err, registry.ErrAdminReauthenticationRequired):
		writeJSON(w, http.StatusForbidden, map[string]string{"code": "reauthentication_required", "message": "Sign in again to continue."})
	case errors.Is(err, registry.ErrAdminSessionInvalid), errors.Is(err, registry.ErrAdminCredentialGone):
		unauthorized(w)
	case err != nil:
		fail(w, err)
	case r.Method == http.MethodPut:
		writeJSON(w, http.StatusNoContent, nil)
	default:
		writeJSON(w, http.StatusCreated, invite)
	}
}
