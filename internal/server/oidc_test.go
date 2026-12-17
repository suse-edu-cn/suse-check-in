package server

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"suse-checkin/internal/config"
	"suse-checkin/internal/oidc"
	"suse-checkin/internal/store"
)

const (
	oidcTestClientID     = "checkin-client"
	oidcTestClientSecret = "client-secret"
	oidcTestKid          = "oaa-k1"
)

type fakeOIDCCode struct {
	sub         string
	redirectURI string
}

type fakeOIDC struct {
	t      *testing.T
	server *httptest.Server
	issuer string
	key    *rsa.PrivateKey
	kid    string

	mu                  sync.Mutex
	seq                 int
	codes               map[string]fakeOIDCCode
	access              map[string]string
	lastBasicUser       string
	lastBasicPass       string
	lastRedirectURI     string
	tokenStatus         int
	tokenError          string
	claimsMutate        func(map[string]any)
	userinfoSubOverride string
	userinfoStatus      int
	profiles            map[string]map[string]any
}

func newFakeOIDC(t *testing.T) *fakeOIDC {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOIDC{
		t:      t,
		key:    key,
		kid:    oidcTestKid,
		codes:  make(map[string]fakeOIDCCode),
		access: make(map[string]string),
		profiles: map[string]map[string]any{
			"42": {
				"sub": "42", "name": "授权用户", "preferred_username": "oauth-tester", "nickname": "oauth-tester",
				"picture": "https://obj.example.com/avatar.png", "student_id": "20240000", "email": "oauth@example.com",
				"department": "技术部", "role": "会员", "level": 10,
			},
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                f.issuer,
			"authorization_endpoint":                f.issuer + "/v2/oauth/authorize",
			"token_endpoint":                        f.issuer + "/v2/oauth/token",
			"userinfo_endpoint":                     f.issuer + "/v2/oauth/userinfo",
			"jwks_uri":                              f.issuer + "/.well-known/jwks.json",
			"response_types_supported":              []string{"code"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"scopes_supported":                      []string{"openid", "profile", "email", "level"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		})
	})
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": f.kid,
			"n": base64.RawURLEncoding.EncodeToString(f.key.PublicKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.key.PublicKey.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("POST /v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		user, pass, _ := r.BasicAuth()
		f.mu.Lock()
		f.lastBasicUser, f.lastBasicPass = user, pass
		f.lastRedirectURI = r.PostForm.Get("redirect_uri")
		status, message := f.tokenStatus, f.tokenError
		code := r.PostForm.Get("code")
		record, found := f.codes[code]
		if found {
			delete(f.codes, code)
		}
		f.mu.Unlock()
		if status != 0 {
			writeJSON(w, status, map[string]string{"error": "invalid_grant", "error_description": message})
			return
		}
		if user != oidcTestClientID || pass != oidcTestClientSecret {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "客户端密钥错误"})
			return
		}
		if r.PostForm.Get("grant_type") != "authorization_code" || !found {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "授权码无效"})
			return
		}
		now := time.Now()
		claims := map[string]any{
			"iss": f.issuer, "sub": record.sub, "aud": oidcTestClientID,
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
			"name": "授权用户", "preferred_username": "oauth-tester", "student_id": "20240000", "email": "oauth@example.com",
		}
		f.mu.Lock()
		mutate := f.claimsMutate
		f.seq++
		accessToken := fmt.Sprintf("oaa_at_%d", f.seq)
		f.access[accessToken] = record.sub
		f.mu.Unlock()
		if mutate != nil {
			mutate(claims)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": accessToken, "token_type": "Bearer", "expires_in": 7200,
			"scope": "openid profile email level", "id_token": f.signIDToken(claims),
		})
	})
	mux.HandleFunc("GET /v2/oauth/userinfo", func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		sub, ok := f.access[token]
		status := f.userinfoStatus
		override := f.userinfoSubOverride
		profile := f.profiles[sub]
		f.mu.Unlock()
		if status != 0 {
			writeJSON(w, status, map[string]string{"error": "server_error", "error_description": "userinfo 不可用"})
			return
		}
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "error_description": "access token 无效或者过期"})
			return
		}
		if override != "" {
			sub = override
		}
		resp := map[string]any{}
		for k, v := range profile {
			resp[k] = v
		}
		resp["sub"] = sub
		writeJSON(w, http.StatusOK, resp)
	})
	f.server = httptest.NewServer(mux)
	f.issuer = f.server.URL
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeOIDC) issueCode(sub string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	code := fmt.Sprintf("oaa_code_%d", f.seq)
	f.codes[code] = fakeOIDCCode{sub: sub}
	return code
}

func (f *fakeOIDC) signIDToken(claims map[string]any) string {
	f.t.Helper()
	headerRaw, err := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": f.kid})
	if err != nil {
		f.t.Fatal(err)
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		f.t.Fatal(err)
	}
	signing := base64.RawURLEncoding.EncodeToString(headerRaw) + "." + base64.RawURLEncoding.EncodeToString(payloadRaw)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, digest[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type oidcTestEnv struct {
	ts  *httptest.Server
	srv *Server
	st  *store.Store
	dir string
	idp *fakeOIDC
}

type oidcEnvOption func(*config.OIDCConfig)

func withOIDCRedirect(raw string) oidcEnvOption {
	return func(cfg *config.OIDCConfig) { cfg.RedirectURL = raw }
}

func newOIDCTestEnv(t *testing.T, dir string, options ...oidcEnvOption) *oidcTestEnv {
	t.Helper()
	idp := newFakeOIDC(t)
	oidcCfg := config.OIDCConfig{
		Issuer:       idp.issuer,
		ClientID:     oidcTestClientID,
		ClientSecret: oidcTestClientSecret,
		SessionTTL:   time.Hour,
	}
	for _, opt := range options {
		opt(&oidcCfg)
	}
	client, err := oidc.New(oidc.Config{
		Issuer:       oidcCfg.Issuer,
		ClientID:     oidcCfg.ClientID,
		ClientSecret: oidcCfg.ClientSecret,
		Timeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, st, dir := buildTestServerWithOIDC(t, dir, client, oidcCfg)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &oidcTestEnv{ts: ts, srv: srv, st: st, dir: dir, idp: idp}
}

func browserClient(t *testing.T) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Jar: jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (e *oidcTestEnv) startLogin(t *testing.T, client *http.Client) *url.URL {
	t.Helper()
	resp, err := client.Get(e.ts.URL + "/api/auth/oidc/login")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("oidc login status = %d, body = %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (e *oidcTestEnv) callback(t *testing.T, client *http.Client, query url.Values) *http.Response {
	t.Helper()
	resp, err := client.Get(e.ts.URL + "/api/auth/oidc/callback?" + query.Encode())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

func (e *oidcTestEnv) loginWithOIDC(t *testing.T, client *http.Client) *http.Response {
	t.Helper()
	authURL := e.startLogin(t, client)
	code := e.idp.issueCode("42")
	return e.callback(t, client, url.Values{"code": {code}, "state": {authURL.Query().Get("state")}})
}

func TestOIDCDisabledByDefault(t *testing.T) {
	ts, _, _, _ := newTestHTTP(t)
	resp, raw := jsonRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/auth/oidc/login", nil)
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), "未启用 OIDC") {
		t.Fatalf("login status = %d, body = %s", resp.StatusCode, raw)
	}
	resp, raw = jsonRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/auth/oidc/callback?code=x&state=y", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("callback status = %d, body = %s", resp.StatusCode, raw)
	}
	resp, raw = jsonRequest(t, ts.Client(), http.MethodGet, ts.URL+"/api/healthz", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"oidcEnabled":false`) {
		t.Fatalf("health status = %d, body = %s", resp.StatusCode, raw)
	}
}

func TestOIDCLoginFlowWithSessionCookie(t *testing.T) {
	env := newOIDCTestEnv(t, t.TempDir())
	client := browserClient(t)

	resp, raw := jsonRequest(t, client, http.MethodGet, env.ts.URL+"/api/healthz", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"oidcEnabled":true`) {
		t.Fatalf("health = %d %s", resp.StatusCode, raw)
	}

	// 1. 跳转到 suseoaa 的授权端点，带齐标准参数
	resp, err := client.Get(env.ts.URL + "/api/auth/oidc/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	authURL, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if authURL.Scheme+"://"+authURL.Host+authURL.Path != env.idp.issuer+"/v2/oauth/authorize" {
		t.Fatalf("authorize url = %s", authURL)
	}
	q := authURL.Query()
	expectedRedirect := env.ts.URL + "/api/auth/oidc/callback"
	if q.Get("response_type") != "code" || q.Get("client_id") != oidcTestClientID || q.Get("redirect_uri") != expectedRedirect ||
		q.Get("scope") != "openid profile email level" || q.Get("state") == "" {
		t.Fatalf("authorize query = %v", q)
	}
	stateCookie := findCookie(resp, oidcStateCookie)
	if stateCookie == nil || stateCookie.Value == "" || !stateCookie.HttpOnly || stateCookie.Path != oidcStatePath || stateCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("state cookie = %+v", stateCookie)
	}
	if findCookie(resp, sessionCookieName) != nil {
		t.Fatal("session cookie should not be set before callback")
	}

	// 2. 回调：用授权码换会话
	code := env.idp.issueCode("42")
	cbResp, err := client.Get(env.ts.URL + "/api/auth/oidc/callback?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound || cbResp.Header.Get("Location") != "/" {
		t.Fatalf("callback status = %d, location = %q", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}
	sessionCookie := findCookie(cbResp, sessionCookieName)
	if sessionCookie == nil || sessionCookie.Value == "" || !sessionCookie.HttpOnly || sessionCookie.Path != "/" ||
		sessionCookie.SameSite != http.SameSiteLaxMode || sessionCookie.MaxAge != 3600 {
		t.Fatalf("session cookie = %+v", sessionCookie)
	}
	if cleared := findCookie(cbResp, oidcStateCookie); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("state cookie should be cleared: %+v", cleared)
	}
	env.idp.mu.Lock()
	basicUser, basicPass, redirectURI := env.idp.lastBasicUser, env.idp.lastBasicPass, env.idp.lastRedirectURI
	env.idp.mu.Unlock()
	if basicUser != oidcTestClientID || basicPass != oidcTestClientSecret || redirectURI != expectedRedirect {
		t.Fatalf("token request = %s:%s redirect=%s", basicUser, basicPass, redirectURI)
	}

	// 3. 会话 Cookie 可以直接访问受保护接口，身份映射到 OAA user_id
	resp, raw = jsonRequest(t, client, http.MethodGet, env.ts.URL+"/api/auth/me", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("me status = %d, body = %s", resp.StatusCode, raw)
	}
	var me meResponse
	if err := json.Unmarshal(raw, &me); err != nil {
		t.Fatal(err)
	}
	if me.User.UserID != 42 || me.User.StudentID != "20240000" || me.User.Name != "授权用户" || me.User.Username != "oauth-tester" ||
		me.User.Email != "oauth@example.com" || me.User.Department != "技术部" || me.User.Role != "会员" || me.User.RoleLevel != 10 ||
		me.User.Avatar.URL == "" {
		t.Fatalf("user = %+v", me.User)
	}

	// 4. 带 Cookie 的写接口可用，数据归属 owner 42
	resp, raw = jsonRequest(t, client, http.MethodPost, env.ts.URL+"/api/accounts", accountBody("20240102"))
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create account status = %d, body = %s", resp.StatusCode, raw)
	}
	resp, raw = jsonRequest(t, client, http.MethodGet, env.ts.URL+"/api/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, body = %s", resp.StatusCode, raw)
	}
	var snapshot stateResponse
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].StudentID != "20240102" {
		t.Fatalf("accounts = %+v", snapshot.Accounts)
	}
	// 另一个 OAA 用户（owner 43）看不到这些数据
	token2 := loginAs(t, env.ts, testOtherOAAAccount, testOtherOAAPassword).Token
	resp, raw = authRequest(t, env.ts.Client(), token2, http.MethodGet, env.ts.URL+"/api/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("other state status = %d, body = %s", resp.StatusCode, raw)
	}
	var other stateResponse
	if err := json.Unmarshal(raw, &other); err != nil {
		t.Fatal(err)
	}
	if len(other.Accounts) != 0 {
		t.Fatalf("owner 2 sees session owner's accounts: %+v", other.Accounts)
	}
}

func TestOIDCLoginClaimsLegacyData(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacyStateJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	env := newOIDCTestEnv(t, dir)
	client := browserClient(t)
	cbResp := env.loginWithOIDC(t, client)
	if cbResp.StatusCode != http.StatusFound || cbResp.Header.Get("Location") != "/" {
		t.Fatalf("callback status = %d, location = %q", cbResp.StatusCode, cbResp.Header.Get("Location"))
	}
	resp, raw := jsonRequest(t, client, http.MethodGet, env.ts.URL+"/api/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state status = %d, body = %s", resp.StatusCode, raw)
	}
	var snapshot stateResponse
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Accounts) != 1 || snapshot.Accounts[0].StudentID != "24100999" || len(snapshot.Runs) != 1 {
		t.Fatalf("legacy data not claimed: accounts=%+v runs=%d", snapshot.Accounts, len(snapshot.Runs))
	}
}

func TestOIDCLogoutRevokesSession(t *testing.T) {
	env := newOIDCTestEnv(t, t.TempDir())
	client := browserClient(t)
	cbResp := env.loginWithOIDC(t, client)
	sessionCookie := findCookie(cbResp, sessionCookieName)
	if sessionCookie == nil {
		t.Fatal("login did not set session cookie")
	}

	resp, raw := jsonRequest(t, client, http.MethodGet, env.ts.URL+"/api/state", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state before logout = %d, body = %s", resp.StatusCode, raw)
	}

	resp, raw = jsonRequest(t, client, http.MethodPost, env.ts.URL+"/api/auth/logout", map[string]string{
		"refresh_token": "",
		"device":        testOAADevice,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("logout status = %d, body = %s", resp.StatusCode, raw)
	}
	if cleared := findCookie(resp, sessionCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("logout should clear session cookie: %+v", cleared)
	}

	// 旧 Cookie 值重放也失效（服务端会话行已删除）
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sessionCookie.Value})
	resp, err := env.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed cookie status = %d", resp.StatusCode)
	}
	if _, err := env.st.GetSession(hashSessionToken(sessionCookie.Value), time.Now()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("session row still exists: %v", err)
	}

	// 没登录时访问受保护接口仍然是 401
	resp2, err := client.Get(env.ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("state after logout = %d", resp2.StatusCode)
	}
}

func TestOIDCCallbackFailures(t *testing.T) {
	assertAuthError := func(t *testing.T, resp *http.Response, want string) {
		t.Helper()
		if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/?auth_error="+want {
			t.Fatalf("status = %d, location = %q, want auth_error=%s", resp.StatusCode, resp.Header.Get("Location"), want)
		}
		if findCookie(resp, sessionCookieName) != nil {
			t.Fatal("failure must not set session cookie")
		}
	}

	t.Run("state mismatch", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		client := browserClient(t)
		env.startLogin(t, client)
		code := env.idp.issueCode("42")
		resp := env.callback(t, client, url.Values{"code": {code}, "state": {"wrong-state"}})
		assertAuthError(t, resp, "state_invalid")
	})
	t.Run("missing state cookie", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		client := browserClient(t)
		resp := env.callback(t, client, url.Values{"code": {"any"}, "state": {"any"}})
		assertAuthError(t, resp, "state_invalid")
	})
	t.Run("provider denied", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		client := browserClient(t)
		authURL := env.startLogin(t, client)
		resp := env.callback(t, client, url.Values{"error": {"access_denied"}, "state": {authURL.Query().Get("state")}})
		assertAuthError(t, resp, "denied")
	})
	t.Run("exchange failed", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		client := browserClient(t)
		authURL := env.startLogin(t, client)
		resp := env.callback(t, client, url.Values{"code": {"unknown-code"}, "state": {authURL.Query().Get("state")}})
		assertAuthError(t, resp, "exchange_failed")
	})
	t.Run("invalid id_token audience", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		env.idp.mu.Lock()
		env.idp.claimsMutate = func(claims map[string]any) { claims["aud"] = "other-client" }
		env.idp.mu.Unlock()
		client := browserClient(t)
		resp := env.loginWithOIDC(t, client)
		assertAuthError(t, resp, "token_invalid")
	})
	t.Run("non numeric subject", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		client := browserClient(t)
		authURL := env.startLogin(t, client)
		code := env.idp.issueCode("not-a-number")
		resp := env.callback(t, client, url.Values{"code": {code}, "state": {authURL.Query().Get("state")}})
		assertAuthError(t, resp, "profile_invalid")
	})
	t.Run("userinfo subject mismatch", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		env.idp.mu.Lock()
		env.idp.userinfoSubOverride = "43"
		env.idp.mu.Unlock()
		client := browserClient(t)
		resp := env.loginWithOIDC(t, client)
		assertAuthError(t, resp, "profile_invalid")
	})
	t.Run("userinfo unavailable", func(t *testing.T) {
		env := newOIDCTestEnv(t, t.TempDir())
		env.idp.mu.Lock()
		env.idp.userinfoStatus = http.StatusInternalServerError
		env.idp.mu.Unlock()
		client := browserClient(t)
		resp := env.loginWithOIDC(t, client)
		assertAuthError(t, resp, "userinfo_failed")
	})
}

func TestOIDCSecureCookieBehindProxy(t *testing.T) {
	env := newOIDCTestEnv(t, t.TempDir())
	client := browserClient(t)

	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/auth/oidc/login", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d", resp.StatusCode)
	}
	authURL, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if got := authURL.Query().Get("redirect_uri"); got != "https://"+strings.TrimPrefix(env.ts.URL, "http://")+"/api/auth/oidc/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	stateCookie := findCookie(resp, oidcStateCookie)
	if stateCookie == nil || !stateCookie.Secure {
		t.Fatalf("state cookie should be Secure: %+v", stateCookie)
	}

	code := env.idp.issueCode("42")
	cbReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/auth/oidc/callback?"+url.Values{"code": {code}, "state": {authURL.Query().Get("state")}}.Encode(), nil)
	cbReq.Header.Set("X-Forwarded-Proto", "https")
	cbReq.AddCookie(stateCookie)
	cbResp, err := client.Do(cbReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = cbResp.Body.Close()
	sessionCookie := findCookie(cbResp, sessionCookieName)
	if cbResp.StatusCode != http.StatusFound || sessionCookie == nil || !sessionCookie.Secure {
		t.Fatalf("callback status = %d, session cookie = %+v", cbResp.StatusCode, sessionCookie)
	}
}

func TestOIDCConfiguredRedirectURL(t *testing.T) {
	custom := "https://checkin.example.com/api/auth/oidc/callback"
	env := newOIDCTestEnv(t, t.TempDir(), withOIDCRedirect(custom))
	client := browserClient(t)
	authURL := env.startLogin(t, client)
	if got := authURL.Query().Get("redirect_uri"); got != custom {
		t.Fatalf("authorize redirect_uri = %q", got)
	}
	code := env.idp.issueCode("42")
	resp := env.callback(t, client, url.Values{"code": {code}, "state": {authURL.Query().Get("state")}})
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
		t.Fatalf("callback status = %d, location = %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	env.idp.mu.Lock()
	redirectURI := env.idp.lastRedirectURI
	env.idp.mu.Unlock()
	if redirectURI != custom {
		t.Fatalf("token redirect_uri = %q", redirectURI)
	}
}
