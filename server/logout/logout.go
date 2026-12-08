package logout

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	log "github.com/sirupsen/logrus"

	"github.com/argoproj/argo-cd/v3/common"
	httputil "github.com/argoproj/argo-cd/v3/util/http"
	jwtutil "github.com/argoproj/argo-cd/v3/util/jwt"
	"github.com/argoproj/argo-cd/v3/util/session"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

const defaultEndSessionLookupTimeout = 5 * time.Second

// NewHandler creates handler serving to do api/logout endpoint. endSessionEndpoint looks up the OIDC
// provider's end_session_endpoint and is used when useEndSessionEndpoint is set in oidc.config; it may be nil.
func NewHandler(settingsMrg *settings.SettingsManager, sessionMgr *session.SessionManager, rootPath, baseHRef string, endSessionEndpoint func() (string, error)) *Handler {
	return &Handler{
		settingsMgr:             settingsMrg,
		rootPath:                rootPath,
		baseHRef:                baseHRef,
		verifyToken:             sessionMgr.VerifyToken,
		revokeToken:             sessionMgr.RevokeToken,
		endSessionEndpoint:      endSessionEndpoint,
		endSessionLookupTimeout: defaultEndSessionLookupTimeout,
	}
}

type Handler struct {
	settingsMgr             *settings.SettingsManager
	rootPath                string
	verifyToken             func(ctx context.Context, tokenString string) (jwt.Claims, string, error)
	revokeToken             func(ctx context.Context, id string, expiringAt time.Duration) error
	baseHRef                string
	endSessionEndpoint      func() (string, error)
	endSessionLookupTimeout time.Duration
}

var (
	tokenPattern             = regexp.MustCompile(`{{token}}`)
	logoutRedirectURLPattern = regexp.MustCompile(`{{logoutRedirectURL}}`)
)

func constructLogoutURL(logoutURL, token, logoutRedirectURL string) string {
	constructedLogoutURL := tokenPattern.ReplaceAllString(logoutURL, token)
	return logoutRedirectURLPattern.ReplaceAllString(constructedLogoutURL, logoutRedirectURL)
}

// ServeHTTP is the logout handler for ArgoCD and constructs OIDC logout URL and redirects to it for OIDC issued sessions,
// and redirects user to '/login' for argocd issued sessions
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var tokenString string
	var oidcConfig *settings.OIDCConfig

	argoCDSettings, err := h.settingsMgr.GetSettings()
	if err != nil {
		http.Error(w, "Failed to retrieve argoCD settings: "+err.Error(), http.StatusInternalServerError)
		return
	}

	argoURL, err := argoCDSettings.ArgoURLForRequest(r)
	if err != nil {
		log.Warnf("unable to find ArgoCD URL from config: %v", err)
	}
	if argoURL == "" {
		// golang does not provide any easy way to determine scheme of current request
		// so redirecting ot http which will auto-redirect too https if necessary
		host := strings.TrimRight(r.Host, "/")
		argoURL = "http://" + host + "/" + strings.TrimRight(strings.TrimLeft(h.rootPath, "/"), "/")
	}

	logoutRedirectURL := strings.TrimRight(strings.TrimLeft(argoURL, "/"), "/")

	cookies := r.Cookies()
	tokenString, err = httputil.JoinCookies(common.AuthCookieName, cookies)
	// Build message safely: only include err when non-nil
	if err != nil {
		http.Error(w, "Failed to retrieve ArgoCD auth token: "+err.Error(), http.StatusBadRequest)
		return
	}
	if tokenString == "" {
		http.Error(w, "Failed to retrieve ArgoCD auth token", http.StatusBadRequest)
		return
	}

	cookiePath := "/" + strings.TrimRight(strings.TrimLeft(h.baseHRef, "/"), "/")
	for _, cookie := range cookies {
		if !strings.HasPrefix(cookie.Name, common.AuthCookieName) {
			continue
		}

		argocdCookie := http.Cookie{
			Name:  cookie.Name,
			Value: "",
		}

		argocdCookie.Path = cookiePath
		w.Header().Add("Set-Cookie", argocdCookie.String())
	}

	if argoCDSettings.SSOAutoLogin {
		pausedCookie := http.Cookie{
			Name:     common.SSOAutoLoginPausedCookieName,
			Value:    cookiePath,
			Path:     cookiePath,
			SameSite: http.SameSiteLaxMode,
		}
		w.Header().Add("Set-Cookie", pausedCookie.String())
	}

	claims, _, err := h.verifyToken(r.Context(), tokenString)
	if err != nil {
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
		return
	}

	mapClaims, err := jwtutil.MapClaims(claims)
	if err != nil {
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
		return
	}

	issuer := jwtutil.StringField(mapClaims, "iss")
	id := jwtutil.StringField(mapClaims, "jti")
	// Workaround for Dex token, because does not have jti.
	if id == "" {
		id = jwtutil.StringField(mapClaims, "at_hash")
	}

	if exp, err := jwtutil.ExpirationTime(mapClaims); err == nil && id != "" {
		ttl := time.Until(exp)
		if ttl <= 0 {
			// Token already expired; no need to persist revocation
			log.Infof("token '%s' already expired, skipping revocation", id)
		} else {
			revokeCtx, cancel := context.WithTimeout(r.Context(), common.TokenRevocationTimeout)
			defer cancel()
			if err := h.revokeToken(revokeCtx, id, ttl); err != nil {
				log.Warnf("failed to invalidate token '%s': %v", id, err)
			}
		}
	}

	oidcConfig = argoCDSettings.OIDCConfig()
	switch {
	case oidcConfig == nil || issuer == session.SessionManagerClaimsIssuer:
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
	case oidcConfig.LogoutURL != "":
		logoutURL := constructLogoutURL(oidcConfig.LogoutURL, tokenString, logoutRedirectURL)
		http.Redirect(w, r, logoutURL, http.StatusSeeOther)
	case oidcConfig.UseEndSessionEndpoint:
		logoutURL := h.endSessionLogoutURL(r.Context(), tokenString, oidcConfig.ClientID, logoutRedirectURL)
		if logoutURL == "" {
			logoutURL = logoutRedirectURL
		}
		http.Redirect(w, r, logoutURL, http.StatusSeeOther)
	default:
		http.Redirect(w, r, logoutRedirectURL, http.StatusSeeOther)
	}
}

func (h *Handler) endSessionLogoutURL(ctx context.Context, token, clientID, logoutRedirectURL string) string {
	if h.endSessionEndpoint == nil {
		log.Warn("useEndSessionEndpoint is set but no OIDC provider is available, redirecting to Argo CD")
		return ""
	}

	type lookup struct {
		endpoint string
		err      error
	}
	result := make(chan lookup, 1)
	go func() {
		endpoint, err := h.endSessionEndpoint()
		result <- lookup{endpoint: endpoint, err: err}
	}()

	timer := time.NewTimer(h.endSessionLookupTimeout)
	defer timer.Stop()

	var res lookup
	select {
	case res = <-result:
	case <-timer.C:
		log.Warnf("timed out after %s looking up the OIDC end_session_endpoint, redirecting to Argo CD", h.endSessionLookupTimeout)
		return ""
	case <-ctx.Done():
		return ""
	}

	if res.err != nil {
		log.Warnf("failed to look up the OIDC end_session_endpoint, redirecting to Argo CD: %v", res.err)
		return ""
	}
	if res.endpoint == "" {
		log.Warn("useEndSessionEndpoint is set but the OIDC provider does not publish an end_session_endpoint, redirecting to Argo CD")
		return ""
	}

	endSessionURL, err := url.Parse(res.endpoint)
	if err != nil {
		log.Warnf("failed to parse the OIDC end_session_endpoint %q, redirecting to Argo CD: %v", res.endpoint, err)
		return ""
	}
	query := endSessionURL.Query()
	query.Set("id_token_hint", token)
	if clientID != "" {
		query.Set("client_id", clientID)
	}
	query.Set("post_logout_redirect_uri", logoutRedirectURL)
	endSessionURL.RawQuery = query.Encode()
	return endSessionURL.String()
}
