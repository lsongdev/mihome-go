package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"maps"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie  = "mihome_panel_session"
	flowCookie     = "__Host-mihome_panel_login"
	maxAuthEntries = 1024
)

type panelSession struct {
	ctx          context.Context
	cancel       context.CancelFunc
	host, origin string
	expires      time.Time
}

type pendingLogin struct {
	loginFlow
	expires time.Time
}

// Entries live in this server process only. Session cancellation also closes
// long-lived API requests, such as SSE, on expiry or logout.
type authStore struct {
	mu       sync.Mutex
	sessions map[string]*panelSession
	pending  map[string]pendingLogin
}

func (a *panelAuth) session(r *http.Request) *panelSession {
	id := a.sessionID(r)
	if id == "" {
		return nil
	}
	a.sessions.mu.Lock()
	defer a.sessions.mu.Unlock()
	s := a.sessions.sessions[id]
	if s != nil && s.ctx.Err() != nil {
		delete(a.sessions.sessions, id)
		return nil
	}
	if s != nil && strings.EqualFold(s.host, r.Host) {
		return s
	}
	return nil
}

func (a *panelAuth) sessionID(r *http.Request) string {
	id := cookieValue(r, "__Host-"+sessionCookie)
	if id == "" && a.external == nil && r.TLS == nil && localPanelHost(r.Host) {
		id = cookieValue(r, sessionCookie)
	}
	return id
}

func sessionCookieName(secure bool) string {
	if secure {
		return "__Host-" + sessionCookie
	}
	return sessionCookie
}

func (s *authStore) addSession(id, host, origin string, expiry time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.sessions, func(_ string, entry *panelSession) bool { return entry.ctx.Err() != nil })
	if len(s.sessions) >= maxAuthEntries {
		return false
	}
	if s.sessions == nil {
		s.sessions = make(map[string]*panelSession)
	}
	ctx, cancel := context.WithDeadline(context.Background(), expiry)
	s.sessions[id] = &panelSession{ctx: ctx, cancel: cancel, host: host, origin: origin, expires: expiry}
	return true
}

func (s *authStore) removeSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry := s.sessions[id]; entry != nil {
		entry.cancel()
		delete(s.sessions, id)
	}
}

func (s *authStore) addFlow(id string, flow loginFlow, expiry time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(s.pending, func(_ string, entry pendingLogin) bool { return !now.Before(entry.expires) })
	if len(s.pending) >= maxAuthEntries {
		return false
	}
	if s.pending == nil {
		s.pending = make(map[string]pendingLogin)
	}
	s.pending[id] = pendingLogin{flow, expiry}
	return true
}

func (s *authStore) takeFlow(id, state string) (loginFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.pending[id]
	if !ok || !time.Now().Before(entry.expires) || subtle.ConstantTimeCompare([]byte(state), []byte(entry.state)) != 1 {
		return loginFlow{}, false
	}
	delete(s.pending, id)
	return entry.loginFlow, true
}

func (s *authStore) removeFlow(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, id)
}

func randomID() string {
	var data [32]byte
	rand.Read(data[:])
	return base64.RawURLEncoding.EncodeToString(data[:])
}

func cookieValue(r *http.Request, name string) string {
	if cookie, err := r.Cookie(name); err == nil {
		return cookie.Value
	}
	return ""
}

func setAuthCookie(w http.ResponseWriter, name, value, path string, secure bool, expiry time.Time) {
	maxAge := -1
	if !expiry.IsZero() {
		maxAge = max(1, int(math.Ceil(time.Until(expiry).Seconds())))
	} else {
		expiry = time.Unix(1, 0)
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: path, Secure: secure, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Expires: expiry, MaxAge: maxAge,
	})
}
