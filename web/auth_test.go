package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const localPanel = "http://localhost:8080"
const publicPanel = "https://panel.example"

func panelRequest(h http.Handler, method, address, form string, setup func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, address, strings.NewReader(form))
	if form != "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if setup != nil {
		setup(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func expectRedirect(t *testing.T, w *httptest.ResponseRecorder, to string) {
	t.Helper()
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != to || w.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("redirect: status %d, headers %v", w.Code, w.Header())
	}
}

func expectUnauthorized(t *testing.T, w *httptest.ResponseRecorder, challenge bool) {
	t.Helper()
	if w.Code != http.StatusUnauthorized || w.Header().Get("X-Panel-Auth") != "required" ||
		(w.Header().Get("WWW-Authenticate") != "") != challenge ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("unauthorized: status %d, headers %v, body %q", w.Code, w.Header(), w.Body)
	}
}

func expectCookie(t *testing.T, w *httptest.ResponseRecorder, name, path string, secure bool) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.Path == path && c.HttpOnly && c.Secure == secure &&
			c.SameSite == http.SameSiteLaxMode && c.Domain == "" && c.MaxAge != 0 {
			return c
		}
	}
	t.Fatalf("missing or invalid %s cookie", name)
	return nil
}

func TestTokenBrowserSession(t *testing.T) {
	var writes atomic.Int32
	streamStarted, streamEnded := make(chan struct{}), make(chan struct{})
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writes.Add(1)
		}
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			close(streamStarted)
			<-r.Context().Done()
			close(streamEnded)
		}
	}), "test-token", nil)
	navigate := func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") }
	w := panelRequest(h, "GET", localPanel+"/", "", navigate)
	expectRedirect(t, w, loginPath)
	w = panelRequest(h, "GET", localPanel+loginPath, "", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `type="password"`) ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action 'self'") {
		t.Fatalf("login page: %d %v %q", w.Code, w.Header(), w.Body)
	}
	for _, path := range []string{"/api", "/api/devices", "/api/events"} {
		expectUnauthorized(t, panelRequest(h, "GET", localPanel+path, "", navigate), false)
	}
	for _, path := range []string{"/api/devices", "/api/events"} {
		expectUnauthorized(t, panelRequest(h, "GET", localPanel+path, "", nil), true)
	}
	w = panelRequest(h, "POST", localPanel+"/api/devices", "", navigate)
	expectUnauthorized(t, w, false)

	origin := func(r *http.Request) { r.Header.Set("Origin", localPanel) }
	w = panelRequest(h, "POST", localPanel+loginPath, "token=wrong", origin)
	if w.Code != 401 || !strings.Contains(w.Body.String(), "无效") || len(w.Result().Cookies()) != 0 ||
		w.Header().Get("WWW-Authenticate") != "" || strings.Contains(w.Body.String(), "token=wrong") {
		t.Fatalf("bad token: %d %v %q", w.Code, w.Header(), w.Body)
	}
	w = panelRequest(h, "POST", localPanel+loginPath+"?token=test-token", "token=", origin)
	if w.Code != 401 || len(w.Result().Cookies()) != 0 {
		t.Fatal("accepted token in URL")
	}
	w = panelRequest(h, "POST", localPanel+loginPath, "token=test-token", nil)
	if w.Code != 403 || len(w.Result().Cookies()) != 0 {
		t.Fatal("accepted login without an origin")
	}
	w = panelRequest(h, "POST", localPanel+loginPath, "token=test-token", origin)
	expectRedirect(t, w, "/")
	session := expectCookie(t, w, sessionCookie, "/", false)
	if session.Value == "" || strings.Contains(session.Value, "test-token") {
		t.Fatal("cookie did not contain an opaque session ID")
	}
	cookie := func(r *http.Request) { r.AddCookie(session) }
	sameOrigin := func(r *http.Request) { cookie(r); origin(r) }
	w = panelRequest(h, "GET", localPanel+"/", "", cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "app.js") || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("signed-in navigation: %d %v", w.Code, w.Header())
	}
	for range 2 {
		w = panelRequest(h, "GET", localPanel+sessionPath, "", cookie)
		if w.Code != 204 || w.Header().Get("X-Panel-Session-Seconds") == "" {
			t.Fatalf("refreshed session: %d %v", w.Code, w.Header())
		}
	}
	w = panelRequest(h, "POST", localPanel+"/api/devices", "", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Origin", "https://evil.example")
	})
	if w.Code != 403 || writes.Load() != 0 {
		t.Fatal("cross-origin write reached API")
	}
	w = panelRequest(h, "POST", localPanel+"/api/devices", "", sameOrigin)
	if w.Code != 200 || writes.Load() != 1 {
		t.Fatal("same-origin write did not reach API")
	}
	streamResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		streamResult <- panelRequest(h, "GET", localPanel+"/api/events", "", cookie)
	}()
	select {
	case <-streamStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("authenticated stream did not start")
	}
	w = panelRequest(h, "GET", localPanel+logoutPath, "", cookie)
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatal("GET logged out")
	}
	w = panelRequest(h, "POST", localPanel+logoutPath, "", sameOrigin)
	expectRedirect(t, w, loginPath)
	if c := expectCookie(t, w, sessionCookie, "/", false); c.MaxAge >= 0 {
		t.Fatal("logout did not clear the cookie")
	}
	expectUnauthorized(t, panelRequest(h, "GET", localPanel+"/api/events", "", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Accept", "text/event-stream")
	}), false)
	select {
	case <-streamEnded:
		w = <-streamResult
		if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatalf("signed-in SSE: %d %v", w.Code, w.Header())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("logout did not cancel the existing stream")
	}
	for _, set := range []func(*http.Request){
		func(r *http.Request) { r.SetBasicAuth("cli", "test-token") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer test-token") },
	} {
		w = panelRequest(h, "POST", localPanel+"/api/devices", "", set)
		if w.Code != 200 {
			t.Fatalf("CLI compatibility: %d %v", w.Code, w.Header())
		}
	}
}

type fakeIdentity struct {
	expires time.Time
	calls   int
}

func (f *fakeIdentity) authorizationURL(flow loginFlow) string {
	return "https://issuer.example/authorize?" + url.Values{"state": {flow.state}}.Encode()
}

func (f *fakeIdentity) authenticate(_ context.Context, flow loginFlow, code string) (time.Time, error) {
	f.calls++
	if code != "approved" || flow.nonce == "" || flow.verifier == "" {
		return time.Time{}, errors.New("upstream denied")
	}
	return f.expires, nil
}

func TestAdapterSession(t *testing.T) {
	identity := &fakeIdentity{expires: time.Now().Add(time.Minute)}
	auth := &Auth{origin: publicPanel, host: "panel.example", providerOrigin: "https://issuer.example", adapter: identity}
	h := Handler(echo{}, "legacy", auth)
	for _, set := range []func(*http.Request){
		func(r *http.Request) { r.SetBasicAuth("cli", "legacy") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer legacy") },
	} {
		expectUnauthorized(t, panelRequest(h, "POST", publicPanel+"/api/devices", "", set), false)
	}
	w := panelRequest(h, "GET", "https://other.example"+loginPath, "", nil)
	if w.Code != 403 {
		t.Fatalf("unexpected Host: %d", w.Code)
	}
	w = panelRequest(h, "GET", "https://other.example/healthz", "", nil)
	if w.Code != 200 {
		t.Fatalf("public health check: %d", w.Code)
	}
	w = panelRequest(h, "GET", publicPanel+loginPath, "", nil)
	if !strings.Contains(w.Body.String(), "通过身份服务登录") || strings.Contains(w.Body.String(), `type="password"`) {
		t.Fatalf("adapter login: %q", w.Body)
	}
	begin := func() (*http.Cookie, string) {
		t.Helper()
		w := panelRequest(h, "POST", publicPanel+loginPath, "token=legacy", func(r *http.Request) {
			r.Header.Set("Origin", publicPanel)
		})
		u, err := url.Parse(w.Header().Get("Location"))
		if w.Code != 303 || err != nil || u.Host != "issuer.example" || u.Query().Get("state") == "" {
			t.Fatalf("authorization redirect: %d %v", w.Code, w.Header())
		}
		return expectCookie(t, w, flowCookie, "/", true), u.Query().Get("state")
	}
	finish := func(flow *http.Cookie, state, code string) *httptest.ResponseRecorder {
		t.Helper()
		query := url.Values{"state": {state}, "code": {code}}.Encode()
		return panelRequest(h, "GET", publicPanel+callbackPath+"?"+query, "", func(r *http.Request) {
			if flow != nil {
				r.AddCookie(flow)
			}
		})
	}
	flow, state := begin()
	expectRedirect(t, finish(nil, state, "approved"), loginPath+"?error=provider")
	expectRedirect(t, finish(flow, "wrong", "approved"), loginPath+"?error=provider")
	if identity.calls != 0 {
		t.Fatal("callback exchanged code without matching state and cookie")
	}
	expectRedirect(t, finish(flow, state, "denied"), loginPath+"?error=provider")
	expectRedirect(t, finish(flow, state, "approved"), loginPath+"?error=provider")

	flow, state = begin()
	w = finish(flow, state, "approved")
	expectRedirect(t, w, "/")
	session := expectCookie(t, w, "__Host-"+sessionCookie, "/", true)
	if !session.Expires.Equal(identity.expires.Truncate(time.Second)) {
		t.Fatalf("cookie expiry = %v, provider expiry = %v", session.Expires, identity.expires)
	}
	cookie := func(r *http.Request) { r.AddCookie(session) }
	w = panelRequest(h, "GET", publicPanel+"/api/events", "", cookie)
	if w.Code != 200 {
		t.Fatalf("cookie API authentication: %d %v", w.Code, w.Header())
	}
	expectRedirect(t, finish(flow, state, "approved"), loginPath+"?error=provider")
	w = panelRequest(h, "POST", publicPanel+logoutPath, "", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Origin", publicPanel)
	})
	expectRedirect(t, w, loginPath)
	expectUnauthorized(t, panelRequest(h, "GET", publicPanel+"/api/events", "", cookie), false)
}

func TestExpiredSessionCannotReachPanelOrAPI(t *testing.T) {
	auth := &panelAuth{token: "legacy"}
	handler := auth.protect(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("expired session reached protected handler")
	}))
	id := randomID()
	auth.sessions.addSession(id, "localhost:8080", localPanel, time.Now().Add(-time.Second))
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: sessionCookie, Value: id}) }
	expectUnauthorized(t, panelRequest(handler, "GET", localPanel+"/api/events", "", cookie), true)
	w := panelRequest(handler, "GET", localPanel+"/", "", func(r *http.Request) {
		cookie(r)
		r.Header.Set("Accept", "text/html")
	})
	expectRedirect(t, w, loginPath)
}

func TestLANTokenLoginOriginAndCookie(t *testing.T) {
	h := Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), "test-token", nil)
	for _, base := range []string{"http://192.168.2.150:8090", "http://zigbee.armbian.lan", "http://mi.armbian.lan", "http://[fd00::2]:8091"} {
		t.Run(base, func(t *testing.T) {
			req := func(path, body, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
				return panelRequest(h, "POST", base+path, body, func(r *http.Request) {
					r.Header.Set("Origin", origin)
					if cookie != nil {
						r.AddCookie(cookie)
					}
				})
			}
			if w := req(loginPath, "token=test-token", "http://other.lan", nil); w.Code != http.StatusForbidden {
				t.Fatalf("cross-origin login: got %d, want 403", w.Code)
			}
			w := req(loginPath, "token=test-token", base, nil)
			expectRedirect(t, w, "/")
			session := expectCookie(t, w, sessionCookie, "/", false)
			if w := req("/api/device", "", base, session); w.Code != http.StatusOK {
				t.Fatalf("same-origin API: got %d, want 200", w.Code)
			}
			expectRedirect(t, req(logoutPath, "", base, session), loginPath)
			if w := req("/api/device", "", base, session); w.Code != http.StatusUnauthorized {
				t.Fatalf("logged-out session: got %d, want 401", w.Code)
			}
		})
	}
	for _, base := range []string{"http://panel.example", "http://8.8.8.8"} {
		w := panelRequest(h, "POST", base+loginPath, "token=test-token", func(r *http.Request) {
			r.Header.Set("Origin", base)
			r.Header.Set("X-Forwarded-Proto", "https")
		})
		if w.Code != http.StatusForbidden || len(w.Result().Cookies()) != 0 {
			t.Fatalf("%s: got %d, want 403 without cookie", base, w.Code)
		}
	}
}
