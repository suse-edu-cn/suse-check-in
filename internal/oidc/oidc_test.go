package oidc

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testClientID     = "checkin-client"
	testClientSecret = "client-secret"
	testRedirectURI  = "https://checkin.example.com/api/auth/oidc/callback"
)

type fakeIdP struct {
	t      *testing.T
	issuer string
	server *httptest.Server
	key    *rsa.PrivateKey
	altKey *rsa.PrivateKey
	kid    string
	altKid string

	mu            sync.Mutex
	discoveryHook func(map[string]any)
	discoveryHits int
	tokenHandler  func(http.ResponseWriter, *http.Request)
	userinfoBody  map[string]any
	tokenForms    []url.Values
	basicUser     string
	basicPass     string
	lastAuth      string
	keys          []map[string]any
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{t: t, kid: "k1", altKid: "k2"}
	var err error
	if f.key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	if f.altKey, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	f.keys = []map[string]any{jwkOf(f.kid, &f.key.PublicKey)}
	f.userinfoBody = map[string]any{
		"sub":                "42",
		"name":               "测试用户",
		"preferred_username": "tester",
		"nickname":           "tester",
		"picture":            "https://obj.example.com/avatar.png",
		"student_id":         "20240000",
		"email":              "tester@example.com",
		"department":         "技术部",
		"role":               "会员",
		"level":              10,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.discoveryHits++
		hook := f.discoveryHook
		f.mu.Unlock()
		doc := map[string]any{
			"issuer":                                f.issuer,
			"authorization_endpoint":                f.issuer + "/v2/oauth/authorize",
			"token_endpoint":                        f.issuer + "/v2/oauth/token",
			"userinfo_endpoint":                     f.issuer + "/v2/oauth/userinfo",
			"jwks_uri":                              f.issuer + "/.well-known/jwks.json",
			"response_types_supported":              []string{"code"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		}
		if hook != nil {
			hook(doc)
		}
		writeTestJSON(w, http.StatusOK, doc)
	})
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		keys := append([]map[string]any(nil), f.keys...)
		f.mu.Unlock()
		writeTestJSON(w, http.StatusOK, map[string]any{"keys": keys})
	})
	mux.HandleFunc("POST /v2/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		user, pass, _ := r.BasicAuth()
		f.mu.Lock()
		f.tokenForms = append(f.tokenForms, r.PostForm)
		f.basicUser, f.basicPass = user, pass
		handler := f.tokenHandler
		f.mu.Unlock()
		if handler != nil {
			handler(w, r)
			return
		}
		if user != testClientID || pass != testClientSecret {
			writeTestJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client", "error_description": "客户端密钥错误"})
			return
		}
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != "good-code" || r.PostForm.Get("redirect_uri") != testRedirectURI {
			writeTestJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "授权码无效"})
			return
		}
		now := time.Now()
		claims := map[string]any{
			"iss": f.issuer, "sub": "42", "aud": testClientID,
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
			"name": "测试用户", "preferred_username": "tester", "student_id": "20240000", "email": "tester@example.com",
		}
		writeTestJSON(w, http.StatusOK, map[string]any{
			"access_token": "at-1", "token_type": "Bearer", "expires_in": 7200,
			"scope": "openid profile email level", "id_token": f.sign(f.key, f.kid, claims, nil),
		})
	})
	mux.HandleFunc("GET /v2/oauth/userinfo", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.lastAuth = r.Header.Get("Authorization")
		body := f.userinfoBody
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer at-1" {
			writeTestJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token", "error_description": "access token 无效或者过期"})
			return
		}
		writeTestJSON(w, http.StatusOK, body)
	})

	f.server = httptest.NewServer(mux)
	f.issuer = f.server.URL
	t.Cleanup(f.server.Close)
	return f
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func jwkOf(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA", "use": "sig", "alg": "RS256", "kid": kid,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func (f *fakeIdP) sign(key *rsa.PrivateKey, kid string, claims map[string]any, header map[string]any) string {
	f.t.Helper()
	h := map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid}
	for k, v := range header {
		h[k] = v
	}
	headerRaw, err := json.Marshal(h)
	if err != nil {
		f.t.Fatal(err)
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		f.t.Fatal(err)
	}
	signing := base64.RawURLEncoding.EncodeToString(headerRaw) + "." + base64.RawURLEncoding.EncodeToString(payloadRaw)
	digest := sha256.Sum256([]byte(signing))
	var sig []byte
	if key == nil {
		sig = []byte("unsigned")
	} else if sig, err = rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:]); err != nil {
		f.t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newTestClient(t *testing.T, f *fakeIdP) *Client {
	t.Helper()
	c, err := New(Config{
		Issuer:       f.issuer,
		ClientID:     testClientID,
		ClientSecret: testClientSecret,
		Timeout:      2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewValidatesConfig(t *testing.T) {
	cases := []Config{
		{Issuer: "ftp://example.com", ClientID: "a", ClientSecret: "b"},
		{Issuer: "https://example.com", ClientID: "", ClientSecret: "b"},
		{Issuer: "https://example.com", ClientID: "a", ClientSecret: ""},
	}
	for _, cfg := range cases {
		if _, err := New(cfg); err == nil {
			t.Fatalf("New(%+v) should fail", cfg)
		}
	}
	c, err := New(Config{Issuer: "https://suseoaa.com/", ClientID: "a", ClientSecret: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if c.Issuer() != "https://suseoaa.com" {
		t.Fatalf("issuer = %q", c.Issuer())
	}
}

func TestDiscoverAndAuthCodeURL(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)
	ctx := context.Background()

	authURL, err := c.AuthCodeURL(ctx, testRedirectURI, "state-123")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != f.issuer+"/auth" {
		t.Fatalf("login endpoint = %s", authURL)
	}
	redirect := u.Query().Get("redirect")
	page, err := url.Parse(redirect)
	if err != nil || !strings.HasPrefix(redirect, "/user/oauth?") || page.Path != "/user/oauth" {
		t.Fatalf("redirect = %q", redirect)
	}
	q := page.Query()
	want := map[string]string{
		"response_type": "code",
		"client_id":     testClientID,
		"redirect_uri":  testRedirectURI,
		"scope":         "openid profile email level",
		"state":         "state-123",
	}
	for k, v := range want {
		if got := q.Get(k); got != v {
			t.Fatalf("query %s = %q, want %q", k, got, v)
		}
	}

	if _, err := c.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	hits := f.discoveryHits
	f.mu.Unlock()
	if hits != 1 {
		t.Fatalf("discovery should be cached, hits = %d", hits)
	}
}

func TestDiscoverRejectsBadDocuments(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)

	f.mu.Lock()
	f.discoveryHook = func(doc map[string]any) { doc["issuer"] = "https://evil.example" }
	f.mu.Unlock()
	if _, err := c.Discover(context.Background()); err == nil || !strings.Contains(err.Error(), "issuer 不匹配") {
		t.Fatalf("issuer mismatch err = %v", err)
	}

	f.mu.Lock()
	f.discoveryHook = func(doc map[string]any) { doc["token_endpoint"] = "https://evil.example/v2/oauth/token" }
	f.mu.Unlock()
	if _, err := c.Discover(context.Background()); err == nil || !strings.Contains(err.Error(), "token_endpoint 无效") {
		t.Fatalf("endpoint mismatch err = %v", err)
	}

	f.mu.Lock()
	f.discoveryHook = func(doc map[string]any) { doc["response_types_supported"] = []string{"token"} }
	f.mu.Unlock()
	if _, err := c.Discover(context.Background()); err == nil {
		t.Fatal("discovery without code response type should fail")
	}
}

func TestExchange(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)
	tokens, err := c.Exchange(context.Background(), "good-code", testRedirectURI)
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "at-1" || tokens.TokenType != "Bearer" || tokens.IDToken == "" || tokens.ExpiresIn != 7200 {
		t.Fatalf("tokens = %+v", tokens)
	}
	f.mu.Lock()
	form := f.tokenForms[0]
	user, pass := f.basicUser, f.basicPass
	f.mu.Unlock()
	if user != testClientID || pass != testClientSecret {
		t.Fatalf("basic auth = %s:%s", user, pass)
	}
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "good-code" || form.Get("redirect_uri") != testRedirectURI {
		t.Fatalf("form = %v", form)
	}
	if _, ok := form["client_secret"]; ok {
		t.Fatal("client_secret should be sent via Basic auth, not form")
	}
}

func TestExchangeErrors(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)

	_, err := c.Exchange(context.Background(), "bad-code", testRedirectURI)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != "invalid_grant" {
		t.Fatalf("bad code err = %v", err)
	}

	f.mu.Lock()
	f.tokenHandler = func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error", "error_description": "boom"})
	}
	f.mu.Unlock()
	_, err = c.Exchange(context.Background(), "good-code", testRedirectURI)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("server error err = %v", err)
	}

	f.mu.Lock()
	f.tokenHandler = func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"access_token": "at-1", "token_type": "Bearer"})
	}
	f.mu.Unlock()
	if _, err := c.Exchange(context.Background(), "good-code", testRedirectURI); err == nil || !strings.Contains(err.Error(), "id_token") {
		t.Fatalf("missing id_token err = %v", err)
	}
}

func TestVerifyIDToken(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)
	now := time.Now()
	baseClaims := func() map[string]any {
		return map[string]any{
			"iss": f.issuer, "sub": "42", "aud": testClientID,
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
			"name": "测试用户", "preferred_username": "tester", "student_id": "20240000", "email": "tester@example.com",
		}
	}

	claims, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, baseClaims(), nil))
	if err != nil {
		t.Fatal(err)
	}
	if claims.Subject != "42" || claims.Name != "测试用户" || claims.StudentID != "20240000" || claims.Email != "tester@example.com" {
		t.Fatalf("claims = %+v", claims)
	}

	// aud 为数组
	audClaims := baseClaims()
	audClaims["aud"] = []string{"other-client", testClientID}
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, audClaims, nil)); err != nil {
		t.Fatalf("array aud: %v", err)
	}

	// 过期：超出 60s 时钟偏差
	expiredClaims := baseClaims()
	expiredClaims["exp"] = now.Add(-2 * time.Minute).Unix()
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, expiredClaims, nil)); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("expired err = %v", err)
	}

	// 60s 偏差内仍有效
	skewClaims := baseClaims()
	skewClaims["exp"] = now.Add(-30 * time.Second).Unix()
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, skewClaims, nil)); err != nil {
		t.Fatalf("within leeway: %v", err)
	}

	// 错误 iss
	badIss := baseClaims()
	badIss["iss"] = "https://evil.example"
	badIss["exp"] = now.Add(time.Hour).Unix()
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, badIss, nil)); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("iss err = %v", err)
	}

	// 错误 aud
	badAud := baseClaims()
	badAud["aud"] = "other-client"
	badAud["exp"] = now.Add(time.Hour).Unix()
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, badAud, nil)); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("aud err = %v", err)
	}

	// 缺 sub
	noSub := baseClaims()
	delete(noSub, "sub")
	noSub["exp"] = now.Add(time.Hour).Unix()
	if _, err := c.VerifyIDToken(context.Background(), f.sign(f.key, f.kid, noSub, nil)); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("sub err = %v", err)
	}

	// alg=none 与非 RS256
	unsigned := f.sign(nil, f.kid, baseClaims(), map[string]any{"alg": "none"})
	if _, err := c.VerifyIDToken(context.Background(), unsigned); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("alg none err = %v", err)
	}
	hs := f.sign(f.key, f.kid, baseClaims(), map[string]any{"alg": "HS256"})
	if _, err := c.VerifyIDToken(context.Background(), hs); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("alg HS256 err = %v", err)
	}

	// 伪造签名：用别的密钥签，但 kid 仍是 k1
	forged := f.sign(f.altKey, f.kid, baseClaims(), nil)
	if _, err := c.VerifyIDToken(context.Background(), forged); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("forged err = %v", err)
	}

	// 未知 kid → 触发 JWKS 刷新；公钥发布后可以通过
	rotated := f.sign(f.altKey, f.altKid, baseClaims(), nil)
	if _, err := c.VerifyIDToken(context.Background(), rotated); err == nil || !strings.Contains(err.Error(), "签名公钥") {
		t.Fatalf("unknown kid err = %v", err)
	}
	f.mu.Lock()
	f.keys = append(f.keys, jwkOf(f.altKid, &f.altKey.PublicKey))
	f.mu.Unlock()
	if _, err := c.VerifyIDToken(context.Background(), rotated); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
}

func TestUserInfo(t *testing.T) {
	f := newFakeIdP(t)
	c := newTestClient(t, f)
	info, err := c.UserInfo(context.Background(), "at-1")
	if err != nil {
		t.Fatal(err)
	}
	if info.Sub != "42" || info.StudentID != "20240000" || info.Department != "技术部" || info.Role != "会员" || info.Level != 10 || info.Picture == "" {
		t.Fatalf("info = %+v", info)
	}
	f.mu.Lock()
	auth := f.lastAuth
	f.mu.Unlock()
	if auth != "Bearer at-1" {
		t.Fatalf("userinfo auth = %q", auth)
	}

	_, err = c.UserInfo(context.Background(), "expired")
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || apiErr.Code != "invalid_token" {
		t.Fatalf("bad token err = %v", err)
	}
}
