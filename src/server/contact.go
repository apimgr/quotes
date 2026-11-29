package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/contact"
	"github.com/apimgr/quotes/src/logging"
	notifications "github.com/apimgr/quotes/src/notification"
)

type notificationMailer struct{ notifier *notifications.Notifier }

func (m notificationMailer) Send(ctx context.Context, message contact.Email) error {
	return m.notifier.Send(ctx, notifications.Message{To: message.To, ReplyTo: message.ReplyTo, Subject: message.Subject, Plain: message.Body, TextOnly: true, Attachment: message.Attachment, AttachmentType: message.ContentType})
}

type ContactHTTPOptions struct {
	Domains              []string
	BlockedWords         []string
	BlockedEmailDomains  []string
	MaxLinks             int
	RejectMarkup         bool
	AbuseEmail           string
	AbuseEmailSet        bool
	Enabled              bool
	AppVersion           string
	CommitHash           string
	OnionOrI2P           bool
	RouteExists          func(string) bool
	LogSpam              func(string, string)
	LogInvalidSecurityID func(string, string, string)
	Types                []string
}

type contactPageData struct {
	Lang, Dir, Theme, Stamp              string
	CSRF                                 string
	Type, Title, FQDN, Token, SecurityID string
	Question, CaptchaID, ReviewToken     string
	CaptchaProvider, CaptchaSiteKey      string
	Error, AbuseEmail, Success           string
	Values                               map[string]string
	Chooser, Review, Security            bool
	Types                                []string
}

type contactResponseStatusKey struct{}

func ContactHandler(service *contact.Service, options ContactHTTPOptions) http.Handler {
	mux := newRouteRegistry()
	mux.HandleFunc("GET /server/contact", func(w http.ResponseWriter, r *http.Request) { serveContactPage(w, r, service, options, nil, false, "") })
	mux.HandleFunc("POST /server/contact", func(w http.ResponseWriter, r *http.Request) { submitContact(w, r, service, options) })
	mux.HandleFunc("GET /server/security/report/{tracking_id}", SecurityStatusHandler(service, options))
	return mux
}

func SecurityStatusHandler(service *contact.Service, options ContactHTTPOptions) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !options.Enabled || !service.Enabled() {
			renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.api.not_found")
			return
		}
		status, err := service.ReadSecurityStatus(r.Context(), r.PathValue("tracking_id"), r.URL.Query().Get("token"), time.Now())
		if err != nil {
			renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.api.not_found")
			return
		}
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		var content strings.Builder
		lang := languageFor(r)
		content.WriteString(`<section><h2>` + html.EscapeString(i18n.Translate(lang, "security_page.status_heading")) + `</h2><p>` + html.EscapeString(i18n.Translate(lang, "security_page.status_"+status.Status)) + `</p></section>`)
		if status.Comment != "" {
			content.WriteString(`<section><h2>` + html.EscapeString(i18n.Translate(lang, "security_page.maintainer_comment")) + `</h2><p>` + html.EscapeString(status.Comment) + `</p></section>`)
		}
		if status.DisclosureDate != "" {
			content.WriteString(`<section><h2>` + html.EscapeString(i18n.Translate(lang, "security_page.disclosure_date")) + `</h2><p>` + html.EscapeString(status.DisclosureDate) + `</p></section>`)
		}
		renderPage(w, r, i18n.Translate(lang, "security_page.status_page_title"), template.HTML(content.String()), nil, 1, 1, themeFor(r), ensureCSRFCookie(w, r), "/")
	}
}

func ContactAPIHandler(service *contact.Service, options ContactHTTPOptions) http.Handler {
	mux := newRouteRegistry()
	mux.HandleFunc("GET /api/"+apiVersion+"/server/contact", func(w http.ResponseWriter, r *http.Request) {
		if service == nil || !options.Enabled || !service.Enabled() {
			writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Not found", nil)
			return
		}
		challenge, err := service.IssueChallenge(r.Context(), languageFor(r))
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not create challenge", nil)
			return
		}
		formToken, err := service.FormToken(time.Now())
		if err != nil {
			writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not create form token", nil)
			return
		}
		data := contactFormDescriptor(challenge, formToken, r.URL.Query().Get("security_id"), service, options.OnionOrI2P)
		securityID := r.URL.Query().Get("security_id")
		if securityID != "" {
			if _, valid := service.ValidateSecurityID(securityID, time.Now()); !valid {
				logInvalidSecurityID(options, r, securityID)
			}
		}
		if options.AbuseEmailSet {
			data["abuse_email"] = options.AbuseEmail
		}
		writeSuccess(w, data)
	})
	mux.HandleFunc("POST /api/"+apiVersion+"/server/contact", func(w http.ResponseWriter, r *http.Request) { submitContactAPI(w, r, service, options) })
	return mux
}

func serveContactPage(w http.ResponseWriter, r *http.Request, service *contact.Service, options ContactHTTPOptions, values map[string]string, review bool, reviewToken string) {
	if service == nil || !options.Enabled || !service.Enabled() {
		renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.api.not_found")
		return
	}
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	lang := languageFor(r)
	types := options.Types
	data := contactPageData{Lang: lang, Dir: i18n.Direction(lang), Theme: themeFor(r), Stamp: currentBuildStamp(r), FQDN: requestOrigin(r), Values: values, Types: types, Review: review, ReviewToken: reviewToken}
	data.Error = contactErrorMessage(lang, r.URL.Query().Get("_error"))
	if options.AbuseEmailSet {
		data.AbuseEmail = options.AbuseEmail
	}
	if values == nil {
		data.Values = map[string]string{}
	}
	securityID := r.URL.Query().Get("security_id")
	if securityID != "" {
		if _, valid := service.ValidateSecurityID(securityID, time.Now()); valid {
			data.Security, data.SecurityID = true, securityID
		} else {
			logInvalidSecurityID(options, r, securityID)
		}
	}
	if review {
		data.Type = data.Values["type"]
		data.Title = contactTitle(lang, data.Type, data.Security)
		writeContactHTML(w, r, data)
		return
	}
	typeName := r.URL.Query().Get("type")
	if data.Security {
		typeName = "security"
	}
	if !validContactType(typeName, data.Security) {
		data.Chooser, data.Title = true, i18n.Translate(lang, "page.title.contact")
		data.FQDN = requestHost(r)
		data.Error = ""
		writeContactHTML(w, r, data)
		return
	}
	data.Type, data.Title = typeName, contactTitle(lang, typeName, data.Security)
	data.SecurityID = securityID
	challenge, err := service.IssueChallenge(r.Context(), lang)
	if err != nil {
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.server_error"), http.StatusInternalServerError)
		return
	}
	data.Question, data.CaptchaID = challenge.Question, challenge.ID
	provider, siteKey := service.CaptchaSettings()
	if options.OnionOrI2P {
		provider, siteKey = contact.CaptchaSimple, ""
	}
	data.CaptchaProvider, data.CaptchaSiteKey = string(provider), siteKey
	data.Token, err = service.FormToken(time.Now())
	if err != nil {
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.server_error"), http.StatusInternalServerError)
		return
	}
	writeContactHTML(w, r, data)
}

func writeContactHTML(w http.ResponseWriter, r *http.Request, data contactPageData) {
	data.CSRF = ensureCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	values := map[string]interface{}{
		"lang": data.Lang, "dir": data.Dir, "theme": data.Theme, "assetStamp": data.Stamp,
		"csrf": data.CSRF, "type": data.Type, "title": data.Title, "fqdn": data.FQDN,
		"token": data.Token, "securityID": data.SecurityID, "question": data.Question,
		"captchaID": data.CaptchaID, "reviewToken": data.ReviewToken,
		"captchaProvider": data.CaptchaProvider, "captchaSiteKey": data.CaptchaSiteKey,
		"error": data.Error, "abuseEmail": data.AbuseEmail, "success": data.Success,
		"values": data.Values, "chooser": data.Chooser, "review": data.Review,
		"security": data.Security, "types": data.Types, "robots": "noindex,nofollow",
		"containerClass": "container-sm", "returnTo": r.URL.RequestURI(),
		"languageName": languageName(data.Lang), "showThemeToggle": true, "currentPath": r.URL.Path,
		"pageLead": i18n.Translate(data.Lang, "page.lead.contact"),
	}
	status := http.StatusOK
	if responseStatus, ok := r.Context().Value(contactResponseStatusKey{}).(int); ok {
		status = responseStatus
	}
	writeHTMLStatus(w, r, contactTemplate, values, status)
}

func contactTitle(lang, kind string, security bool) string {
	if security {
		return i18n.Translate(lang, "contact.title.security")
	}
	switch kind {
	case "abuse":
		return i18n.Translate(lang, "contact.title.abuse")
	case "dmca":
		return i18n.Translate(lang, "contact.title.dmca")
	case "privacy":
		return i18n.Translate(lang, "contact.title.privacy")
	default:
		return i18n.Translate(lang, "page.title.contact")
	}
}

func validContactType(kind string, security bool) bool {
	if security {
		return kind == "security"
	}
	return kind == "abuse" || kind == "dmca" || kind == "privacy"
}

func submitContact(w http.ResponseWriter, r *http.Request, service *contact.Service, options ContactHTTPOptions) {
	if service == nil || !options.Enabled || !service.Enabled() {
		renderLocalizedErrorPage(w, r, http.StatusNotFound, "errors.api.title.not_found", "errors.api.not_found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.bad_request"), http.StatusBadRequest)
		return
	}
	values := formValues(r)
	securityID := values["security_id"]
	_, security := service.ValidateSecurityID(securityID, time.Now())
	if securityID != "" && !security {
		logInvalidSecurityID(options, r, securityID)
	}
	if !validContactOrigin(r) {
		contactSpam(service, options, r, "origin")
		renderContactError(w, r, service, options, values, "Please submit the form from this site", securityID)
		return
	}
	if err := validateContactFields(values, security, options, r); err != nil {
		if err.Error() == "Your message could not be sent" {
			contactSpam(service, options, r, "content")
		}
		renderContactError(w, r, service, options, values, err.Error(), securityID)
		return
	}
	step := values["step"]
	if step == "" {
		step = "submit"
	}
	if step == "confirm" {
		validReview := service.VerifyReviewToken(values["review_token"], values, time.Now())
		if values["confirmed"] != "true" || !validReview {
			token, _ := service.ReviewToken(values, "", time.Now())
			clone := r.Clone(r.Context())
			clone.URL = &url.URL{Path: "/server/contact", RawQuery: "type=" + url.QueryEscape(values["type"]) + "&_error=" + url.QueryEscape("Please read the details and confirm")}
			if securityID != "" {
				clone.URL.RawQuery += "&security_id=" + url.QueryEscape(securityID)
			}
			serveContactPage(w, clone, service, options, values, true, token)
			return
		}
		allowed, retry, _ := service.CheckRate(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
			http.Error(w, i18n.Translate(languageFor(r), "errors.api.rate_limited"), http.StatusTooManyRequests)
			return
		}
		if values["website"] != "" {
			contactSpam(service, options, r, "honeypot")
			renderContactSuccess(w, r, "Your message has been sent.")
			return
		}
		if !security && service.IsDuplicate(values, time.Now()) {
			contactSpam(service, options, r, "duplicate")
			http.Redirect(w, r, "/server/contact?type="+url.QueryEscape(values["type"]), http.StatusSeeOther)
			return
		}
		if security {
			report := securityReportFromFields(values, r, options)
			window, _ := service.ValidateSecurityID(securityID, time.Now())
			submission, err := service.StoreSecurityReport(r.Context(), report, window, requestOrigin(r))
			if err != nil {
				renderContactError(w, r, service, options, values, "Your report could not be delivered. Please try again later.", securityID)
				return
			}
			auditSecurityReport(r, submission.TrackingID, submission.Notified, report.Severity, report.Component)
			service.CountAccepted(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
			confirmation := i18n.TranslateFormat(languageFor(r), "contact.api.security_report_received", map[string]string{"tracking_id": submission.TrackingID})
			if submission.AckSent {
				confirmation += " " + i18n.Translate(languageFor(r), "contact.api.security_report_acknowledgment")
			}
			renderContactSuccess(w, r, confirmation)
			return
		}
		if err := service.SendContact(r.Context(), values["type"], values); err != nil {
			renderContactError(w, r, service, options, values, "Your message could not be sent", securityID)
			return
		}
		service.CountAccepted(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
		service.RememberSubmission(values, time.Now())
		renderContactSuccess(w, r, "Your message has been sent.")
		return
	}
	if step == "edit" {
		if !service.VerifyReviewToken(values["review_token"], values, time.Now()) {
			renderContactError(w, r, service, options, values, "Please read the details and confirm", securityID)
			return
		}
		renderContactError(w, r, service, options, values, "", securityID)
		return
	}
	if step != "submit" {
		renderContactError(w, r, service, options, values, "Invalid submission", securityID)
		return
	}
	if !service.ConsumeFormToken(values["form_token"], time.Now()) {
		contactSpam(service, options, r, "fill_time")
		renderContactError(w, r, service, options, values, "Please wait a moment and submit again", securityID)
		return
	}
	if (options.OnionOrI2P && values["captcha_response"] != "") || !service.VerifyCaptcha(r.Context(), values["captcha_id"], values["captcha_answer"], values["captcha_response"], remoteIP(r)) {
		contactSpam(service, options, r, "captcha")
		renderContactError(w, r, service, options, values, "Please answer the challenge correctly", securityID)
		return
	}
	allowed, retry, _ := service.CheckRate(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.rate_limited"), http.StatusTooManyRequests)
		return
	}
	flags := ""
	if values["website"] != "" {
		flags = "d"
	}
	reviewToken, err := service.ReviewToken(values, flags, time.Now())
	if err != nil {
		http.Error(w, i18n.Translate(languageFor(r), "errors.api.server_error"), http.StatusInternalServerError)
		return
	}
	serveContactPage(w, r, service, options, values, true, reviewToken)
}

func submitContactAPI(w http.ResponseWriter, r *http.Request, service *contact.Service, options ContactHTTPOptions) {
	if service == nil || !options.Enabled || !service.Enabled() {
		writeError(w, r, http.StatusNotFound, "NOT_FOUND", "Not found", nil)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
	var raw map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeError(w, r, http.StatusBadRequest, "BAD_REQUEST", "Invalid request body", nil)
		return
	}
	values := make(map[string]string, len(raw))
	for key, value := range raw {
		if value != nil {
			values[key] = fmt.Sprint(value)
		}
	}
	if _, supplied := values["website"]; supplied {
		writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", "Unknown field", map[string]interface{}{"field": "website"})
		return
	}
	step := values["step"]
	if step == "" {
		step = "submit"
	}
	if step == "confirm" {
		validReview := service.VerifyReviewToken(values["review_token"], values, time.Now())
		if values["confirmed"] != "true" || !validReview {
			contactSpam(service, options, r, "review")
			writeFreshAPIReview(w, r, service, values)
			return
		}
		allowed, retry, _ := service.CheckRate(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
			writeError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "Please try again later", nil)
			return
		}
		securityID := values["security_id"]
		window, security := service.ValidateSecurityID(securityID, time.Now())
		if values["type"] == "security" && security {
			report := securityReportFromFields(values, r, options)
			submission, err := service.StoreSecurityReport(r.Context(), report, window, requestOrigin(r))
			if err != nil {
				writeLocalizedError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "contact.api.report_delivery_failed", nil)
				return
			}
			auditSecurityReport(r, submission.TrackingID, submission.Notified, report.Severity, report.Component)
			service.CountAccepted(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
			message := i18n.TranslateFormat(languageFor(r), "contact.api.security_report_received", map[string]string{"tracking_id": submission.TrackingID})
			if submission.AckSent {
				message += " " + i18n.Translate(languageFor(r), "contact.api.security_report_acknowledgment")
			}
			writeSuccess(w, map[string]string{"tracking_id": submission.TrackingID, "message": message})
			return
		}
		if security {
			writeFreshAPIReview(w, r, service, values)
			return
		}
		if service.IsDuplicate(values, time.Now()) {
			contactSpam(service, options, r, "duplicate")
			writeSuccess(w, map[string]string{"message": i18n.Translate(languageFor(r), "contact.api.message_sent")})
			return
		}
		if err := service.SendContact(r.Context(), values["type"], values); err != nil {
			writeLocalizedError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "contact.api.message_delivery_failed", nil)
			return
		}
		service.CountAccepted(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
		service.RememberSubmission(values, time.Now())
		writeSuccess(w, map[string]string{"message": i18n.Translate(languageFor(r), "contact.api.message_sent")})
		return
	}
	securityID := values["security_id"]
	_, security := service.ValidateSecurityID(securityID, time.Now())
	if securityID != "" && !security {
		logInvalidSecurityID(options, r, securityID)
	}
	if err := validateContactFields(values, security, options, r); err != nil {
		if err.Error() == "Your message could not be sent" {
			contactSpam(service, options, r, "content")
		}
		contactAPIValidationError(w, r, service, contactValidationField(err), "Invalid contact form values")
		return
	}
	if !service.ConsumeFormToken(values["form_token"], time.Now()) {
		contactSpam(service, options, r, "fill_time")
		contactAPIValidationError(w, r, service, "form_token", "Please wait a moment and submit again")
		return
	}
	if (options.OnionOrI2P && values["captcha_response"] != "") || !service.VerifyCaptcha(r.Context(), values["captcha_id"], values["captcha_answer"], values["captcha_response"], remoteIP(r)) {
		contactSpam(service, options, r, "captcha")
		contactAPIValidationError(w, r, service, "captcha", "Captcha is invalid")
		return
	}
	allowed, retry, _ := service.CheckRate(remoteIP(r), values["email"], time.Now(), options.OnionOrI2P)
	if !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
		writeError(w, r, http.StatusTooManyRequests, "RATE_LIMITED", "Please try again later", nil)
		return
	}
	flags := ""
	if values["website"] != "" {
		flags = "d"
	}
	review, err := service.ReviewToken(values, flags, time.Now())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not prepare review", nil)
		return
	}
	subject := values["subject"]
	if security {
		subject = values["summary"]
	}
	writeSuccess(w, map[string]interface{}{"review": map[string]string{"type": values["type"], "email": values["email"], "subject": subject}, "review_token": review, "confirm_after_seconds": service.ReviewMinSeconds(), "form_token": values["form_token"]})
}

func contactFormDescriptor(challenge contact.Challenge, token, securityID string, service *contact.Service, onionOrI2P bool) map[string]interface{} {
	fields := []map[string]interface{}{
		{"name": "name", "type": "text", "required": true, "max_length": 100}, {"name": "email", "type": "email", "required": true, "max_length": 254},
		{"name": "type", "type": "enum", "required": true, "max_length": nil, "options": []string{"abuse", "dmca", "privacy"}}, {"name": "reported_url", "type": "url", "required": false, "required_when": map[string]interface{}{"field": "type", "in": []string{"abuse", "dmca"}}, "max_length": 2048},
		{"name": "reason", "type": "enum", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "abuse"}, "max_length": nil}, {"name": "copyrighted_work", "type": "textarea", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "dmca"}, "max_length": 2000},
		{"name": "good_faith", "type": "checkbox", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "dmca"}, "max_length": nil}, {"name": "accuracy", "type": "checkbox", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "dmca"}, "max_length": nil},
		{"name": "signature", "type": "text", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "dmca"}, "max_length": 100}, {"name": "request_kind", "type": "enum", "required": false, "required_when": map[string]interface{}{"field": "type", "equals": "privacy"}, "max_length": nil},
		{"name": "subject", "type": "text", "required": true, "max_length": 200}, {"name": "message", "type": "textarea", "required": true, "max_length": 5000}, {"name": "captcha", "type": "captcha", "required": true, "max_length": nil},
	}
	if _, valid := service.ValidateSecurityID(securityID, time.Now()); valid {
		fields = append(fields[:2], []map[string]interface{}{{"name": "type", "type": "hidden", "required": true, "max_length": nil}, {"name": "security_id", "type": "hidden", "required": true, "max_length": 16}, {"name": "researcher_gpg", "type": "textarea", "required": false, "max_length": 16384, "max_length_when": []map[string]interface{}{{"prefix": "https://", "max_length": 2048}}}, {"name": "component", "type": "text", "required": true, "max_length": 255}, {"name": "endpoint", "type": "text", "required": false, "max_length": 2048}, {"name": "severity", "type": "enum", "required": true, "max_length": nil, "options": []string{"critical", "high", "medium", "low", "informational"}}, {"name": "summary", "type": "text", "required": true, "max_length": 200}, {"name": "steps", "type": "textarea", "required": true, "max_length": 10000}, {"name": "impact", "type": "textarea", "required": true, "max_length": 5000}, {"name": "suggested_fix", "type": "textarea", "required": false, "max_length": 5000}, {"name": "cve_requested", "type": "checkbox", "required": false, "max_length": nil}, {"name": "disclosure_days", "type": "number", "required": false, "max_length": nil}, {"name": "credit_preference", "type": "enum", "required": true, "max_length": nil, "options": []string{"name", "handle", "no", "anon"}}, {"name": "credit_handle", "type": "text", "required": false, "required_when": map[string]string{"field": "credit_preference", "equals": "handle"}, "max_length": 100}, {"name": "agreement", "type": "checkbox", "required": true, "max_length": nil}, {"name": "captcha", "type": "captcha", "required": true, "max_length": nil}}...)
	}
	for _, field := range fields {
		if _, ok := field["required_when"]; !ok {
			field["required_when"] = nil
		}
		if _, ok := field["max_length_when"]; !ok {
			field["max_length_when"] = nil
		}
	}
	types := []string{"abuse", "dmca", "privacy"}
	if _, valid := service.ValidateSecurityID(securityID, time.Now()); valid {
		types = []string{"security"}
	}
	provider, siteKey := service.CaptchaSettings()
	if onionOrI2P {
		provider, siteKey = contact.CaptchaSimple, ""
	}
	simple := map[string]interface{}{"provider": "simple", "captcha_id": challenge.ID, "question": challenge.Question}
	captcha := map[string]interface{}(simple)
	if provider != contact.CaptchaSimple {
		captcha = map[string]interface{}{"provider": provider, "site_key": siteKey, "fallback": simple}
	}
	return map[string]interface{}{"fields": fields, "captcha": captcha, "form_token": token, "types": types, "security_url": "/server/security", "abuse_email": ""}
}

func formValues(r *http.Request) map[string]string {
	out := make(map[string]string, len(r.Form))
	for key, values := range r.Form {
		if len(values) == 0 {
			continue
		}
		switch key {
		case "g-recaptcha-response", "h-captcha-response":
			if out["captcha_response"] != "" {
				out["captcha_response"] = "multiple"
			} else {
				out["captcha_response"] = values[0]
			}
		default:
			out[key] = values[0]
		}
	}
	return out
}

func validateContactFields(v map[string]string, security bool, options ContactHTTPOptions, r *http.Request) error {
	common := []string{"type", "name", "email", "website", "form_token", "step", "review_token", "confirmed", "captcha_id", "captcha_answer", "captcha_response"}
	fields := map[string][]string{"abuse": {"subject", "message", "reported_url", "reason"}, "dmca": {"subject", "message", "reported_url", "copyrighted_work", "good_faith", "accuracy", "signature"}, "privacy": {"subject", "message", "request_kind"}, "security": {"security_id", "researcher_gpg", "component", "endpoint", "severity", "summary", "steps", "impact", "suggested_fix", "cve_requested", "disclosure_days", "credit_preference", "credit_handle", "agreement"}}
	allowed := make(map[string]bool)
	for _, key := range common {
		allowed[key] = true
	}
	for _, key := range fields[v["type"]] {
		allowed[key] = true
	}
	for field, value := range v {
		if !allowed[field] {
			return fmt.Errorf("unknown field: %s", field)
		}
		if !utf8.ValidString(value) {
			return fmt.Errorf("invalid UTF-8 in %s", field)
		}
		for _, character := range value {
			if character >= 0x202a && character <= 0x202e || character >= 0x2066 && character <= 0x2069 || character >= 0x200b && character <= 0x200f || character == 0xfeff {
				return fmt.Errorf("invalid character in %s", field)
			}
		}
	}
	kind := v["type"]
	if !validContactType(kind, security) {
		return errors.New("choose an available report type")
	}
	if strings.TrimSpace(v["name"]) == "" || len([]rune(strings.TrimSpace(v["name"]))) > 100 {
		return errors.New("name is required and must be at most 100 characters")
	}
	if strings.ContainsAny(v["name"], "\r\n\x00") {
		return errors.New("invalid name")
	}
	if strings.TrimSpace(v["form_token"]) == "" {
		return errors.New("form token is required")
	}
	for field, limit := range map[string]int{"type": 10, "website": 200, "form_token": 128, "step": 10, "review_token": 300, "captcha_id": 32, "captcha_answer": 32, "captcha_response": 4096} {
		if len([]rune(v[field])) > limit {
			return fmt.Errorf("%s is too long", field)
		}
	}
	address, err := mail.ParseAddress(v["email"])
	if err != nil || address.Address != strings.TrimSpace(v["email"]) || strings.ContainsAny(v["email"], ",;<>\r\n") || len(v["email"]) > 254 {
		return errors.New("enter one valid email address")
	}
	if security {
		limits := map[string]int{"researcher_gpg": 16384, "component": 255, "endpoint": 2048, "severity": 16, "summary": 200, "steps": 10000, "impact": 5000, "suggested_fix": 5000, "credit_handle": 100}
		for key, maximum := range limits {
			if len([]rune(v[key])) > maximum {
				return fmt.Errorf("%s is too long", key)
			}
		}
		if strings.HasPrefix(v["researcher_gpg"], "https://") && len(v["researcher_gpg"]) > 2048 {
			return errors.New("researcher_gpg is too long")
		}
		if strings.HasPrefix(v["researcher_gpg"], "https://") {
			parsed, err := url.Parse(v["researcher_gpg"])
			if err != nil || parsed.Host == "" {
				return errors.New("invalid researcher GPG URL")
			}
		}
		for _, key := range []string{"component", "severity", "summary", "steps", "impact", "credit_preference"} {
			if strings.TrimSpace(v[key]) == "" {
				return fmt.Errorf("%s is required", key)
			}
		}
		if !contains([]string{"critical", "high", "medium", "low", "informational"}, v["severity"]) {
			return errors.New("invalid severity")
		}
		if !contains([]string{"name", "handle", "no", "anon"}, v["credit_preference"]) {
			return errors.New("invalid credit preference")
		}
		if v["credit_preference"] == "handle" && strings.TrimSpace(v["credit_handle"]) == "" {
			return errors.New("credit_handle is required")
		}
		if _, err := strconv.Atoi(v["disclosure_days"]); v["disclosure_days"] != "" && err != nil {
			return errors.New("invalid disclosure timeline")
		}
		if v["agreement"] != "true" {
			return errors.New("coordinated disclosure agreement is required")
		}
		if v["endpoint"] != "" {
			if len(strings.TrimSpace(v["endpoint"])) > 2048 {
				return errors.New("endpoint is too long")
			}
			if strings.Contains(v["endpoint"], "://") {
				parsed, err := url.Parse(v["endpoint"])
				if err != nil || parsed.Host == "" {
					return errors.New("invalid endpoint URL")
				}
			}
		}
		return nil
	}
	if strings.TrimSpace(v["subject"]) == "" || len([]rune(strings.TrimSpace(v["subject"]))) > 200 || strings.ContainsAny(v["subject"], "\r\n\x00") {
		return errors.New("subject is required and must be at most 200 characters")
	}
	if strings.TrimSpace(v["message"]) == "" || len([]rune(strings.TrimSpace(v["message"]))) > 5000 {
		return errors.New("message is required and must be at most 5000 characters")
	}
	if len([]rune(v["copyrighted_work"])) > 2000 || len([]rune(v["signature"])) > 100 {
		return errors.New("DMCA fields are too long")
	}
	for _, domain := range options.BlockedEmailDomains {
		if strings.EqualFold(strings.Split(address.Address, "@")[1], strings.TrimPrefix(domain, "@")) {
			return errors.New("your message could not be sent")
		}
	}
	if options.RejectMarkup {
		for key, value := range v {
			if key == "captcha_answer" || key == "captcha_id" || key == "form_token" || key == "review_token" {
				continue
			}
			if hasMarkup(value) {
				return errors.New("your message could not be sent")
			}
		}
	}
	for key, value := range v {
		if key == "name" || key == "subject" {
			if len(externalLinkPattern.FindAllString(value, -1)) != 0 {
				return errors.New("your message could not be sent")
			}
			continue
		}
		if contains([]string{"email", "form_token", "review_token", "captcha_id", "captcha_answer", "captcha_response", "website", "step", "confirmed", "type"}, key) {
			continue
		}
		if hasExternalOrManyLinks(value, r, options) {
			return errors.New("your message could not be sent")
		}
	}
	for _, blocked := range options.BlockedWords {
		for _, value := range v {
			if strings.Contains(strings.ToLower(value), strings.ToLower(blocked)) {
				return errors.New("your message could not be sent")
			}
		}
	}
	switch kind {
	case "abuse":
		if err := validReportedURL(v["reported_url"], r, options); err != nil {
			return err
		}
		if !contains([]string{"illegal_content", "terms_violation", "harassment", "malware_phishing", "other"}, v["reason"]) {
			return errors.New("invalid reason")
		}
	case "dmca":
		if err := validReportedURL(v["reported_url"], r, options); err != nil {
			return err
		}
		if v["copyrighted_work"] == "" || v["good_faith"] != "true" || v["accuracy"] != "true" || v["signature"] == "" {
			return errors.New("DMCA statements and signature are required")
		}
	case "privacy":
		if !contains([]string{"access", "export", "deletion", "correction", "opt_out", "other"}, v["request_kind"]) {
			return errors.New("request kind is required")
		}
	}
	return nil
}

var externalLinkPattern = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://[^\s<>]+|www\.[a-z0-9.-]+|\b[a-z0-9.-]+\.[a-z]{2,}(?:/[^\s<>]*)?)`)
var markupPattern = regexp.MustCompile(`(?i)(<\s*/?\s*[a-z!][^>]*>|\[[/]*(?:url|img|b)(?:[=\s\]])|&(?:lt|gt|#0*60|#0*62);)`)

func hasMarkup(value string) bool {
	return markupPattern.MatchString(value) || markupPattern.MatchString(html.UnescapeString(value))
}

func hasExternalOrManyLinks(value string, r *http.Request, options ContactHTTPOptions) bool {
	withoutEmails := regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`).ReplaceAllString(value, "")
	matches := externalLinkPattern.FindAllString(withoutEmails, -1)
	if len(matches) > options.MaxLinks {
		return true
	}
	for _, raw := range matches {
		if strings.Contains(raw, "@") {
			continue
		}
		host := ""
		if strings.Contains(raw, "://") {
			parsed, err := url.Parse(raw)
			if err != nil {
				return true
			}
			host = parsed.Hostname()
		} else {
			parsed, err := url.Parse("//" + raw)
			if err == nil && parsed.Host != "" {
				host = parsed.Hostname()
			}
		}
		if host == "" {
			return true
		}
		host = strings.ToLower(strings.TrimPrefix(host, "www."))
		allowed := strings.ToLower(strings.Split(r.Host, ":")[0]) == host
		for _, domain := range options.Domains {
			if strings.EqualFold(strings.TrimPrefix(domain, "."), host) {
				allowed = true
			}
		}
		if !allowed {
			return true
		}
	}
	return false
}

func validReportedURL(value string, r *http.Request, options ContactHTTPOptions) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || len(value) > 2048 {
		return errors.New("your message could not be sent")
	}
	host := strings.ToLower(strings.Split(parsed.Host, ":")[0])
	allowed := strings.EqualFold(host, strings.Split(r.Host, ":")[0])
	for _, domain := range options.Domains {
		if strings.EqualFold(host, strings.TrimPrefix(strings.ToLower(domain), ".")) {
			allowed = true
		}
	}
	if !allowed || parsed.Path == "" || parsed.Path == "/" || strings.HasPrefix(parsed.Path, "/api/") || parsed.Path == "/server/contact" {
		return errors.New("your message could not be sent")
	}
	if options.RouteExists == nil || !options.RouteExists(parsed.Path) {
		return errors.New("your message could not be sent")
	}
	return nil
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}
func remoteIP(r *http.Request) string { return clientIP(r) }
func contactSpam(service *contact.Service, options ContactHTTPOptions, r *http.Request, reason string) {
	service.SpamBlocked(remoteIP(r), reason, time.Now(), options.OnionOrI2P)
	if options.LogSpam != nil {
		options.LogSpam(reason, remoteIP(r))
	}
}

func logInvalidSecurityID(options ContactHTTPOptions, r *http.Request, id string) {
	sum := sha256.Sum256([]byte(id))
	prefix := hex.EncodeToString(sum[:])[:8]
	if options.LogInvalidSecurityID != nil {
		options.LogInvalidSecurityID(remoteIP(r), r.UserAgent(), prefix)
		return
	}
	if logger := requestLogger(r); logger != nil {
		_ = logger.Log(logging.KindSecurity, logging.Event{Level: "warn", Message: "security.security_id_invalid", Fields: map[string]any{"event": "security.security_id_invalid", "ip": remoteIP(r), "user_agent": r.UserAgent(), "id_sha256_prefix": prefix}})
	}
}

func optionsOnionOrI2PFromRequest(r *http.Request) bool {
	host := strings.ToLower(r.Host)
	return strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".i2p")
}

func contactValidationField(err error) string {
	if err == nil {
		return "form"
	}
	message := strings.ToLower(err.Error())
	fields := []string{"name", "email", "type", "subject", "message", "reported_url", "reason", "copyrighted_work", "good_faith", "accuracy", "signature", "request_kind", "security_id", "researcher_gpg", "component", "endpoint", "severity", "summary", "steps", "impact", "suggested_fix", "cve_requested", "disclosure_days", "credit_preference", "credit_handle", "agreement", "form_token", "review_token", "captcha_id", "captcha_answer", "captcha_response", "website", "step", "confirmed"}
	for _, field := range fields {
		if strings.Contains(message, field) {
			return field
		}
	}
	return "form"
}

func contactAPIValidationError(w http.ResponseWriter, r *http.Request, service *contact.Service, field, message string) {
	challenge, challengeErr := service.IssueChallenge(r.Context(), languageFor(r))
	token, tokenErr := service.FormToken(time.Now())
	details := map[string]interface{}{"field": field}
	if challengeErr == nil {
		provider, siteKey := service.CaptchaSettings()
		if optionsOnionOrI2PFromRequest(r) {
			provider, siteKey = contact.CaptchaSimple, ""
		}
		simple := map[string]interface{}{"provider": "simple", "captcha_id": challenge.ID, "question": challenge.Question}
		captcha := map[string]interface{}(simple)
		if provider != contact.CaptchaSimple {
			captcha = map[string]interface{}{"provider": provider, "site_key": siteKey, "fallback": simple}
		}
		details["captcha"] = captcha
	}
	if tokenErr == nil {
		details["form_token"] = token
	}
	writeError(w, r, http.StatusBadRequest, "VALIDATION_FAILED", message, details)
}

func writeFreshAPIReview(w http.ResponseWriter, r *http.Request, service *contact.Service, values map[string]string) {
	token, err := service.ReviewToken(values, "", time.Now())
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, "SERVER_ERROR", "Could not prepare review", nil)
		return
	}
	subject := values["subject"]
	if values["type"] == "security" {
		subject = values["summary"]
	}
	writeSuccess(w, map[string]interface{}{"review": map[string]string{"type": values["type"], "email": values["email"], "subject": subject}, "review_token": token, "confirm_after_seconds": service.ReviewMinSeconds(), "message": i18n.Translate(languageFor(r), "contact.api.review_prompt")})
}

func validContactOrigin(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") != "" && r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}
	if origin == "" {
		return false
	}
	parsed, err := url.Parse(origin)
	return err == nil && strings.EqualFold(parsed.Host, r.Host) && (parsed.Scheme == "http" || parsed.Scheme == "https")
}

func requestHost(r *http.Request) string { return r.Host }

func contactErrorKey(message string) string {
	if strings.HasPrefix(message, "contact.error.") {
		switch message {
		case "contact.error.origin", "contact.error.confirm", "contact.error.captcha", "contact.error.wait", "contact.error.delivery_failed", "contact.error.invalid_submission", "contact.error.validation":
			return message
		default:
			return "contact.error.validation"
		}
	}
	lower := strings.ToLower(message)
	switch {
	case strings.Contains(lower, "please submit the form"):
		return "contact.error.origin"
	case strings.Contains(lower, "please read the details"):
		return "contact.error.confirm"
	case strings.Contains(lower, "challenge") || strings.Contains(lower, "captcha"):
		return "contact.error.captcha"
	case strings.Contains(lower, "wait a moment"):
		return "contact.error.wait"
	case strings.Contains(lower, "form token"):
		return "contact.error.wait"
	case strings.Contains(lower, "could not be sent") || strings.Contains(lower, "could not be delivered"):
		return "contact.error.delivery_failed"
	case strings.Contains(lower, "invalid submission"):
		return "contact.error.invalid_submission"
	case strings.TrimSpace(message) == "":
		return ""
	default:
		return "contact.error.validation"
	}
}

func contactErrorMessage(lang, message string) string {
	key := contactErrorKey(message)
	if key == "" {
		return ""
	}
	return i18n.Translate(lang, key)
}

func renderContactError(w http.ResponseWriter, r *http.Request, service *contact.Service, options ContactHTTPOptions, values map[string]string, message, securityID string) {
	clone := r.Clone(context.WithValue(r.Context(), contactResponseStatusKey{}, http.StatusBadRequest))
	clone.URL = &url.URL{Path: "/server/contact", RawQuery: "type=" + url.QueryEscape(values["type"]) + "&_error=" + url.QueryEscape(contactErrorKey(message))}
	if securityID != "" {
		clone.URL.RawQuery += "&security_id=" + url.QueryEscape(securityID)
	}
	serveContactPage(w, clone, service, options, values, false, "")
}

func localizedContactSuccess(lang, message string) string {
	if message == "Your message has been sent." {
		return i18n.Translate(lang, "contact.api.message_sent")
	}
	return message
}

func renderContactSuccess(w http.ResponseWriter, r *http.Request, message string) {
	lang := languageFor(r)
	data := contactPageData{Lang: lang, Dir: i18n.Direction(lang), Theme: themeFor(r), Stamp: currentBuildStamp(r), Title: i18n.Translate(lang, "contact.received"), Success: localizedContactSuccess(lang, message), Values: map[string]string{}}
	writeContactHTML(w, r, data)
}

func securityReportFromFields(values map[string]string, r *http.Request, options ContactHTTPOptions) contact.SecurityReport {
	days, _ := strconv.Atoi(values["disclosure_days"])
	return contact.SecurityReport{Name: values["name"], Email: values["email"], ResearcherGPG: values["researcher_gpg"], Component: values["component"], Endpoint: values["endpoint"], Severity: strings.ToLower(values["severity"]), Summary: values["summary"], Steps: values["steps"], Impact: values["impact"], SuggestedFix: values["suggested_fix"], CVERequested: values["cve_requested"] == "true", DisclosureDays: days, CreditPreference: values["credit_preference"], CreditHandle: values["credit_handle"], Agreement: values["agreement"] == "true", UserAgent: r.UserAgent(), AppVersion: options.AppVersion, CommitHash: options.CommitHash, Timestamp: time.Now().UTC(), Language: submitterEmailLanguage(r)}
}
