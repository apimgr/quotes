package server

import (
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func ccpaOptedOut(r *http.Request) bool {
	cookie, err := r.Cookie("ccpa_opt_out")
	return err == nil && cookie.Value == "true"
}

func writeCCPAOptOut(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: "ccpa_opt_out", Value: "true", Path: "/", MaxAge: 31536000,
		Expires: time.Now().Add(365 * 24 * time.Hour), Secure: requestScheme(r) == "https",
		SameSite: http.SameSiteLaxMode,
	})
}

func ccpaHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !config.Get().Server.Privacy.Data.Sold {
		renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.privacy.opt_out_unavailable")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/server/privacy#ccpa-opt-out", http.StatusSeeOther)
		return
	}
	if !validCSRF(r) {
		renderLocalizedErrorPage(w, r, http.StatusForbidden, "errors.api.title.forbidden", "errors.form.rejected")
		return
	}
	if strings.EqualFold(r.FormValue("ccpa_opt_out"), "on") {
		writeCCPAOptOut(w, r)
	} else {
		clearCookie(w, r, "ccpa_opt_out")
	}
	target := preferenceRedirect(r, "/server/privacy")
	if target == "/" {
		target = "/server/privacy#ccpa-opt-out"
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}
