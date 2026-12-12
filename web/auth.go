package web

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"html/template"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	loginPath      = "/auth/login"
	callbackPath   = "/auth/callback"
	logoutPath     = "/auth/logout"
	sessionPath    = "/auth/session"
	loginStylePath = "/auth/login.css"
)

type loginFlow struct {
	state, nonce, verifier string
}

// identityAdapter handles external browser sign-in. The panel owns the login
// transaction, browser session, and all authorization around device routes.
type identityAdapter interface {
	authorizationURL(loginFlow) string
	authenticate(context.Context, loginFlow, string) (time.Time, error)
}

// Auth is the configured external authentication mode and its public origin.
type Auth struct {
	origin         string
	host           string
	providerOrigin string
	adapter        identityAdapter
}

type panelAuth struct {
	token    string
	external *Auth
	sessions authStore
}

func (a *panelAuth) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		if a.external != nil && !strings.EqualFold(r.Host, a.external.host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}

		switch r.Method + " " + r.URL.Path {
		case "GET " + loginPath, "HEAD " + loginPath:
			if a.session(r) != nil {
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			var message string
			switch r.URL.Query().Get("error") {
			case "expired":
				message = "会话已过期，请重新登录。"
			case "provider":
				message = "身份服务登录失败或账号无权限，请重试。"
			}
			a.loginPage(w, http.StatusOK, message)
		case "GET " + loginStylePath, "HEAD " + loginStylePath:
			next.ServeHTTP(w, r)
		case "POST " + loginPath:
			a.login(w, r)
		case "GET " + callbackPath:
			if a.external == nil {
				http.NotFound(w, r)
				return
			}
			a.callback(w, r)
		case "POST " + logoutPath:
			a.logout(w, r)
		case "GET " + sessionPath:
			if session := a.session(r); session != nil {
				h.Set("X-Panel-Session-Seconds", strconv.Itoa(int(time.Until(session.expires).Seconds())))
				w.WriteHeader(http.StatusNoContent)
			} else if a.external == nil && !browserRequest(r) && authorized(r, a.token) {
				w.WriteHeader(http.StatusNoContent)
			} else {
				a.unauthorized(w, r)
			}
		default:
			if session := a.session(r); session != nil {
				if r.Method != http.MethodGet && r.Method != http.MethodHead &&
					!strings.EqualFold(r.Header.Get("Origin"), session.origin) {
					http.Error(w, "forbidden origin", http.StatusForbidden)
					return
				}
				ctx, cancel := context.WithCancel(r.Context())
				stop := context.AfterFunc(session.ctx, cancel)
				defer cancel()
				defer stop()
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			if navigation(r) {
				http.Redirect(w, r, loginPath, http.StatusSeeOther)
				return
			}
			if a.external == nil && !browserRequest(r) && authorized(r, a.token) {
				next.ServeHTTP(w, r)
				return
			}
			a.unauthorized(w, r)
		}
	})
}

func browserRequest(r *http.Request) bool {
	return r.Header.Get("Sec-Fetch-Mode") != "" || r.Header.Get("Sec-Fetch-Site") != ""
}

func navigation(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		return false
	}
	mode := r.Header.Get("Sec-Fetch-Mode")
	return mode == "navigate" || (mode == "" && strings.Contains(r.Header.Get("Accept"), "text/html"))
}

func (a *panelAuth) unauthorized(w http.ResponseWriter, r *http.Request) {
	if a.external == nil && !browserRequest(r) && !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		w.Header().Set("WWW-Authenticate", `Basic realm="mihome", charset="UTF-8"`)
	}
	w.Header().Set("X-Panel-Auth", "required")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	w.Write([]byte(`{"error":{"code":"panel_auth_required","message":"请登录管理面板"}}`))
}

// formOrigin checks the browser origin of security-sensitive form submissions.
// A reverse proxy must forward Host. Forwarded TLS headers are not trusted.
func (a *panelAuth) formOrigin(r *http.Request) (string, bool) {
	origin := r.Header.Get("Origin")
	if a.external != nil {
		return a.external.origin, strings.EqualFold(origin, a.external.origin)
	}
	if strings.EqualFold(origin, "https://"+r.Host) ||
		(r.TLS == nil && localPanelHost(r.Host) && strings.EqualFold(origin, "http://"+r.Host)) {
		return origin, true
	}
	return "", false
}

// localPanelHost permits plain HTTP only for local token login. A public
// hostname or a proxy-supplied TLS header is not evidence of a private origin.
func localPanelHost(host string) bool {
	if IsLoopback(host) {
		return true
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return ip.IsPrivate()
	}
	for _, suffix := range []string{".lan", ".local", ".home.arpa"} {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (a *panelAuth) login(w http.ResponseWriter, r *http.Request) {
	origin, ok := a.formOrigin(r)
	if !ok {
		a.loginPage(w, http.StatusForbidden, "登录请求来源无效。请从同一个内网地址或 HTTPS 入口打开面板。")
		return
	}
	if a.session(r) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if a.external != nil {
		id := randomID()
		flow := loginFlow{state: randomID(), nonce: randomID(), verifier: randomID()}
		a.sessions.removeFlow(cookieValue(r, flowCookie))
		expiry := time.Now().Add(5 * time.Minute)
		if !a.sessions.addFlow(id, flow, expiry) {
			a.loginPage(w, http.StatusServiceUnavailable, "登录请求过多，请稍后重试。")
			return
		}
		setAuthCookie(w, flowCookie, id, "/", true, expiry)
		http.Redirect(w, r, a.external.adapter.authorizationURL(flow), http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("token")), []byte(a.token)) != 1 {
		a.loginPage(w, http.StatusUnauthorized, "API token 无效，请重试。")
		return
	}
	a.startSession(w, r, origin, time.Time{})
}

func (a *panelAuth) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := r.URL.Query()
	flow, ok := a.sessions.takeFlow(cookieValue(r, flowCookie), query.Get("state"))
	if ok {
		setAuthCookie(w, flowCookie, "", "/", true, time.Time{})
	}
	if !ok || query.Get("code") == "" || query.Has("error") {
		http.Redirect(w, r, loginPath+"?error=provider", http.StatusSeeOther)
		return
	}
	expires, err := a.external.adapter.authenticate(r.Context(), flow, query.Get("code"))
	if err != nil || !time.Now().Before(expires) {
		http.Redirect(w, r, loginPath+"?error=provider", http.StatusSeeOther)
		return
	}
	a.startSession(w, r, a.external.origin, expires)
}

func (a *panelAuth) startSession(w http.ResponseWriter, r *http.Request, origin string, limit time.Time) {
	expires := time.Now().Add(8 * time.Hour)
	if !limit.IsZero() && limit.Before(expires) {
		expires = limit
	}
	id := randomID()
	if !a.sessions.addSession(id, r.Host, origin, expires) {
		// Use the clean login URL even when this was an OIDC callback.
		http.Redirect(w, r, loginPath+"?error=provider", http.StatusSeeOther)
		return
	}
	secure := strings.HasPrefix(strings.ToLower(origin), "https://")
	setAuthCookie(w, sessionCookieName(secure), id, "/", secure, expires)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *panelAuth) logout(w http.ResponseWriter, r *http.Request) {
	origin, ok := a.formOrigin(r)
	if !ok {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if session := a.session(r); session != nil && strings.EqualFold(session.origin, origin) {
		a.sessions.removeSession(a.sessionID(r))
	}
	secure := strings.HasPrefix(strings.ToLower(origin), "https://")
	setAuthCookie(w, sessionCookieName(secure), "", "/", secure, time.Time{})
	http.Redirect(w, r, loginPath, http.StatusSeeOther)
}

//go:embed auth.html
var loginHTML string

var loginTemplate = template.Must(template.New("login").Parse(loginHTML))

func (a *panelAuth) loginPage(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	formAction := "'self'"
	if a.external != nil {
		formAction += " " + a.external.providerOrigin
	}
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action "+formAction+"; base-uri 'none'; frame-ancestors 'none'")
	// Form POSTs need a real Origin header. Some browsers send "null"
	// when the form page uses no-referrer.
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	loginTemplate.Execute(w, struct {
		External bool
		Message  string
	}{a.external != nil, message})
}
