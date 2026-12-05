package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

const (
	sessionCookie = "bionicpro_session"
	stateCookie   = "bionicpro_login"
	sessionTTL    = 30 * time.Minute // простой сессии, продлевается на каждом запросе; больше access_token (2 мин)
	rotationGrace = 10 * time.Second // старый session id ещё живёт, пока не долетят параллельные запросы
	loginTTL      = 5 * time.Minute
)

type session struct {
	mu         sync.Mutex // параллельные запросы одной сессии не обновляют токены одновременно
	access     string
	accessExp  time.Time
	refreshEnc []byte // refresh_token в памяти только зашифрованным
	user       userInfo
	expires    time.Time
}

type userInfo struct {
	Username string   `json:"username"`
	Name     string   `json:"name,omitempty"`
	Roles    []string `json:"roles"`
}

type pendingLogin struct {
	verifier string
	expires  time.Time
}

type server struct {
	oauth    *oauth2.Config
	frontURL string
	gcm      cipher.AEAD
	api      *httputil.ReverseProxy

	mu       sync.Mutex
	sessions map[string]*session
	retired  map[string]time.Time // старые session id после ротации и до какого времени их принимаем
	logins   map[string]pendingLogin
}

func main() {
	publicKC := env("KEYCLOAK_PUBLIC_URL", "http://localhost:8080")
	internalKC := env("KEYCLOAK_INTERNAL_URL", "http://keycloak:8080")
	realm := env("KEYCLOAK_REALM", "reports-realm")

	key := make([]byte, 32)
	if k := os.Getenv("SESSION_KEY"); k != "" {
		var err error
		if key, err = base64.StdEncoding.DecodeString(k); err != nil || len(key) != 32 {
			log.Fatal("SESSION_KEY должен быть 32 байтами в base64")
		}
	} else {
		rand.Read(key)
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)

	s := &server{
		oauth: &oauth2.Config{
			ClientID:     env("CLIENT_ID", "bionicpro-auth"),
			ClientSecret: os.Getenv("CLIENT_SECRET"),
			RedirectURL:  env("REDIRECT_URL", "http://localhost:3000/auth/callback"),
			Scopes:       []string{"openid", "profile"},
			Endpoint: oauth2.Endpoint{
				// браузер идёт в Keycloak снаружи, обмен кода идёт по внутренней сети
				AuthURL:   publicKC + "/realms/" + realm + "/protocol/openid-connect/auth",
				TokenURL:  internalKC + "/realms/" + realm + "/protocol/openid-connect/token",
				AuthStyle: oauth2.AuthStyleInParams,
			},
		},
		frontURL: env("FRONTEND_URL", "http://localhost:3000/"),
		gcm:      gcm,
		sessions: map[string]*session{},
		retired:  map[string]time.Time{},
		logins:   map[string]pendingLogin{},
	}
	if u := os.Getenv("REPORTS_API_URL"); u != "" {
		target, err := url.Parse(u)
		if err != nil {
			log.Fatal(err)
		}
		s.api = httputil.NewSingleHostReverseProxy(target)
	}

	go s.cleanup()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("GET /auth/me", s.me)
	mux.HandleFunc("POST /auth/logout", s.logout)
	mux.HandleFunc("/api/", s.proxy)

	addr := env("LISTEN_ADDR", ":8000")
	log.Println("bionicpro-auth слушает", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	state := randomID()
	verifier := oauth2.GenerateVerifier()
	s.mu.Lock()
	s.logins[state] = pendingLogin{verifier: verifier, expires: time.Now().Add(loginTTL)}
	s.mu.Unlock()
	// state дублируем в cookie: callback примем только в том же браузере, где начинали вход
	setCookie(w, stateCookie, state, int(loginTTL.Seconds()))
	http.Redirect(w, r, s.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

func (s *server) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	c, err := r.Cookie(stateCookie)
	if err != nil || c.Value != state {
		http.Error(w, "bad state", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	pl, ok := s.logins[state]
	delete(s.logins, state)
	s.mu.Unlock()
	if !ok || time.Now().After(pl.expires) {
		http.Error(w, "login expired", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		// например, пользователь отказал в согласии: возвращаем на фронт, сессию не создаём
		setCookie(w, stateCookie, "", -1)
		http.Redirect(w, r, s.frontURL+"?login_error="+url.QueryEscape(e), http.StatusFound)
		return
	}

	tok, err := s.oauth.Exchange(r.Context(), r.URL.Query().Get("code"), oauth2.VerifierOption(pl.verifier))
	if err != nil {
		log.Println("обмен кода:", err)
		http.Error(w, "token exchange failed", http.StatusBadGateway)
		return
	}
	sess, err := s.newSession(tok)
	if err != nil {
		log.Println("сессия:", err)
		http.Error(w, "bad token", http.StatusBadGateway)
		return
	}
	sid := randomID()
	s.mu.Lock()
	s.sessions[sid] = sess
	s.mu.Unlock()

	setCookie(w, stateCookie, "", -1)
	setCookie(w, sessionCookie, sid, int(sessionTTL.Seconds()))
	http.Redirect(w, r, s.frontURL, http.StatusFound)
}

func (s *server) me(w http.ResponseWriter, r *http.Request) {
	snap, ok := s.authorize(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(snap.user)
}

func (s *server) proxy(w http.ResponseWriter, r *http.Request) {
	if s.api == nil {
		http.NotFound(w, r)
		return
	}
	snap, ok := s.authorize(w, r)
	if !ok {
		return
	}
	r.Header.Del("Cookie")
	r.Header.Set("Authorization", "Bearer "+snap.access)
	r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api")
	s.api.ServeHTTP(w, r)
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		sess := s.sessions[c.Value]
		// убираем все id этой сессии, включая ещё не вычищенные старые
		for k, v := range s.sessions {
			if v == sess {
				delete(s.sessions, k)
				delete(s.retired, k)
			}
		}
		s.mu.Unlock()
		if sess != nil {
			s.endKeycloakSession(sess)
		}
	}
	setCookie(w, sessionCookie, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

// snapshot: то, что нужно обработчику, скопированное под замком сессии
type snapshot struct {
	user   userInfo
	access string
}

// authorize проверяет сессию, при необходимости обновляет access_token по refresh_token
// и перевыпускает session id (защита от session fixation).
func (s *server) authorize(w http.ResponseWriter, r *http.Request) (snapshot, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return snapshot{}, false
	}
	s.mu.Lock()
	sess := s.sessions[c.Value]
	graceUntil, isRetired := s.retired[c.Value]
	s.mu.Unlock()
	if sess == nil {
		setCookie(w, sessionCookie, "", -1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return snapshot{}, false
	}
	// запрос со старым id, ушедший параллельно с тем, который его ротировал, обслуживаем ещё 10 секунд
	if isRetired && time.Now().After(graceUntil) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return snapshot{}, false
	}

	sess.mu.Lock()
	if time.Now().After(sess.expires) {
		sess.mu.Unlock()
		setCookie(w, sessionCookie, "", -1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return snapshot{}, false
	}
	if time.Until(sess.accessExp) < 10*time.Second {
		if err := s.refresh(r.Context(), sess); err != nil {
			sess.expires = time.Time{} // сессия мертва, cleanup уберёт все её id
			sess.mu.Unlock()
			log.Println("refresh:", err)
			setCookie(w, sessionCookie, "", -1)
			http.Error(w, "session expired", http.StatusUnauthorized)
			return snapshot{}, false
		}
	}
	sess.expires = time.Now().Add(sessionTTL)
	snap := snapshot{user: sess.user, access: sess.access}
	sess.mu.Unlock()

	if !isRetired {
		sid := randomID()
		s.mu.Lock()
		s.sessions[sid] = sess
		s.retired[c.Value] = time.Now().Add(rotationGrace)
		s.mu.Unlock()
		setCookie(w, sessionCookie, sid, int(sessionTTL.Seconds()))
	}
	return snap, true
}

// refresh вызывается под sess.mu
func (s *server) refresh(ctx context.Context, sess *session) error {
	rt, err := s.decrypt(sess.refreshEnc)
	if err != nil {
		return err
	}
	tok, err := s.oauth.TokenSource(ctx, &oauth2.Token{RefreshToken: rt}).Token()
	if err != nil {
		return err
	}
	fresh, err := s.newSession(tok)
	if err != nil {
		return err
	}
	sess.access, sess.accessExp, sess.refreshEnc, sess.user = fresh.access, fresh.accessExp, fresh.refreshEnc, fresh.user
	return nil
}

func (s *server) newSession(tok *oauth2.Token) (*session, error) {
	claims, err := jwtClaims(tok.AccessToken)
	if err != nil {
		return nil, err
	}
	sess := &session{
		access:     tok.AccessToken,
		accessExp:  tok.Expiry,
		refreshEnc: s.encrypt(tok.RefreshToken),
		expires:    time.Now().Add(sessionTTL),
		user: userInfo{
			Username: claims.PreferredUsername,
			Name:     claims.Name,
			Roles:    claims.RealmAccess.Roles,
		},
	}
	return sess, nil
}

func (s *server) endKeycloakSession(sess *session) {
	sess.mu.Lock()
	rt, err := s.decrypt(sess.refreshEnc)
	sess.mu.Unlock()
	if err != nil {
		return
	}
	form := url.Values{
		"client_id":     {s.oauth.ClientID},
		"client_secret": {s.oauth.ClientSecret},
		"refresh_token": {rt},
	}
	// logout по refresh_token идёт бэкчаннелом, через внутренний адрес Keycloak
	u := strings.Replace(s.oauth.Endpoint.TokenURL, "/token", "/logout", 1)
	resp, err := http.PostForm(u, form)
	if err != nil {
		log.Println("logout в Keycloak:", err)
		return
	}
	resp.Body.Close()
}

func (s *server) cleanup() {
	for range time.Tick(time.Minute) {
		now := time.Now()
		s.mu.Lock()
		for k, v := range s.sessions {
			v.mu.Lock()
			expired := now.After(v.expires)
			v.mu.Unlock()
			if expired {
				delete(s.sessions, k)
			}
		}
		for k, until := range s.retired {
			if now.After(until) {
				delete(s.sessions, k)
				delete(s.retired, k)
			}
		}
		for k, v := range s.logins {
			if now.After(v.expires) {
				delete(s.logins, k)
			}
		}
		s.mu.Unlock()
	}
}

type claims struct {
	PreferredUsername string `json:"preferred_username"`
	Name              string `json:"name"`
	RealmAccess       struct {
		Roles []string `json:"roles"`
	} `json:"realm_access"`
}

// Подпись не проверяем: токен получен напрямую от Keycloak по бэкчаннелу.
// Проверяет его сервис, которому мы его передаём.
func jwtClaims(token string) (claims, error) {
	var c claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("not a jwt")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c)
}

func (s *server) encrypt(plain string) []byte {
	nonce := make([]byte, s.gcm.NonceSize())
	rand.Read(nonce)
	return s.gcm.Seal(nonce, nonce, []byte(plain), nil)
}

func (s *server) decrypt(enc []byte) (string, error) {
	n := s.gcm.NonceSize()
	if len(enc) < n {
		return "", errors.New("short ciphertext")
	}
	plain, err := s.gcm.Open(nil, enc[:n], enc[n:], nil)
	return string(plain), err
}

func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

func randomID() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
