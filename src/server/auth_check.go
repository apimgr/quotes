package server

import (
	"crypto/subtle"
	"net/http"

	owners "github.com/apimgr/quotes/src/owner"
)

func authCheckHandler(ownerService *owners.Service, operatorToken string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearerToken(r)
		if token == "" {
			writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Valid bearer token required", nil)
			return
		}
		if operatorToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(operatorToken)) == 1 {
			writeSuccess(w, map[string]string{"kind": "operator"})
			return
		}
		if ownerService != nil {
			if _, err := ownerService.Validate(r.Context(), token); err == nil {
				writeSuccess(w, map[string]string{"kind": "owner"})
				return
			}
		}
		writeError(w, r, http.StatusUnauthorized, "UNAUTHORIZED", "Valid bearer token required", nil)
	}
}
