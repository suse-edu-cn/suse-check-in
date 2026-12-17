// Package oidc 实现标准 OIDC 授权码客户端：发现文档、授权跳转、服务端换取
// token、JWKS 校验 id_token 签名与声明、读取 userinfo。只依赖标准库。
package oidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxBodyBytes       = 1 << 20
	discoveryTTL       = time.Hour
	jwksTTL            = 10 * time.Minute
	clockLeeway        = 60 * time.Second
	defaultHTTPTimeout = 15 * time.Second
	// 与 OAA 后台 suse_checkin 应用登记的 scope 保持一致。
	defaultScopes = "openid profile email level"
	minRSAKeyBits = 2048
)

// ErrTokenInvalid 表示 id_token 未通过签名、算法或声明校验。
var ErrTokenInvalid = errors.New("id_token 无效")

// Error 是 token / userinfo 端点返回的标准 OAuth 错误。
type Error struct {
	Status      int
	Code        string
	Description string
}

func (e *Error) Error() string {
	msg := e.Code
	if e.Description != "" {
		if msg != "" {
			msg += ": "
		}
		msg += e.Description
	}
	if msg == "" {
		return fmt.Sprintf("OIDC 请求失败（HTTP %d）", e.Status)
	}
	return fmt.Sprintf("OIDC 返回错误 %s（HTTP %d）", msg, e.Status)
}

type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	Scopes       string
	Timeout      time.Duration
}

// Discovery 是 /.well-known/openid-configuration 里本客户端用到的字段。
type Discovery struct {
	Issuer                   string   `json:"issuer"`
	AuthorizationEndpoint    string   `json:"authorization_endpoint"`
	TokenEndpoint            string   `json:"token_endpoint"`
	UserinfoEndpoint         string   `json:"userinfo_endpoint"`
	JWKSURI                  string   `json:"jwks_uri"`
	ResponseTypesSupported   []string `json:"response_types_supported"`
	TokenEndpointAuthMethods []string `json:"token_endpoint_auth_methods_supported"`
	IDTokenAlgorithms        []string `json:"id_token_signing_alg_values_supported"`
}

type TokenResponse struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	IDToken     string `json:"id_token"`
	Scope       string `json:"scope"`
	ExpiresIn   int64  `json:"expires_in"`
}

// Audience 兼容 id_token 里 aud 为字符串或字符串数组两种写法。
type Audience []string

func (a *Audience) UnmarshalJSON(raw []byte) error {
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		*a = Audience{single}
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		return errors.New("aud 字段格式不正确")
	}
	*a = Audience(list)
	return nil
}

func (a Audience) Contains(v string) bool { return slices.Contains(a, v) }

type IDTokenClaims struct {
	Issuer            string   `json:"iss"`
	Subject           string   `json:"sub"`
	Audience          Audience `json:"aud"`
	Expiry            int64    `json:"exp"`
	IssuedAt          int64    `json:"iat"`
	Name              string   `json:"name"`
	PreferredUsername string   `json:"preferred_username"`
	Nickname          string   `json:"nickname"`
	StudentID         string   `json:"student_id"`
	Email             string   `json:"email"`
}

type UserInfo struct {
	Sub               string `json:"sub"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
	Nickname          string `json:"nickname"`
	Picture           string `json:"picture"`
	StudentID         string `json:"student_id"`
	Email             string `json:"email"`
	Department        string `json:"department"`
	Role              string `json:"role"`
	Level             uint64 `json:"level"`
}

type jwk struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type jwksDoc struct {
	Keys []jwk `json:"keys"`
}

type Client struct {
	issuer       string
	issuerURL    *url.URL
	clientID     string
	clientSecret string
	scopes       string
	http         *http.Client
	now          func() time.Time

	mu          sync.Mutex
	discovery   *Discovery
	discoveryAt time.Time
	keys        map[string]*rsa.PublicKey
	keysAt      time.Time
}

func New(cfg Config) (*Client, error) {
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	issuerURL, err := url.Parse(issuer)
	if err != nil || (issuerURL.Scheme != "http" && issuerURL.Scheme != "https") || issuerURL.Host == "" || issuerURL.RawQuery != "" || issuerURL.Fragment != "" {
		return nil, fmt.Errorf("OIDC issuer 无效: %q", cfg.Issuer)
	}
	if strings.TrimSpace(cfg.ClientID) == "" || cfg.ClientSecret == "" {
		return nil, errors.New("OIDC client_id 与 client_secret 不能为空")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	scopes := strings.TrimSpace(cfg.Scopes)
	if scopes == "" {
		scopes = defaultScopes
	}
	return &Client{
		issuer:       issuer,
		issuerURL:    issuerURL,
		clientID:     strings.TrimSpace(cfg.ClientID),
		clientSecret: cfg.ClientSecret,
		scopes:       scopes,
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: time.Now,
	}, nil
}

func (c *Client) Issuer() string { return c.issuer }

func (c *Client) Discover(ctx context.Context) (Discovery, error) {
	now := c.now()
	c.mu.Lock()
	if c.discovery != nil && now.Before(c.discoveryAt.Add(discoveryTTL)) {
		cached := *c.discovery
		c.mu.Unlock()
		return cached, nil
	}
	c.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return Discovery{}, fmt.Errorf("创建 OIDC 发现请求: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Discovery{}, fmt.Errorf("请求 OIDC 发现文档失败: %w", err)
	}
	raw, err := readLimited(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return Discovery{}, fmt.Errorf("读取 OIDC 发现文档失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return Discovery{}, fmt.Errorf("OIDC 发现文档返回 HTTP %d: %s", resp.StatusCode, errorSnippet(raw))
	}
	var doc Discovery
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Discovery{}, errors.New("OIDC 发现文档不是合法 JSON")
	}
	if err := c.validateDiscovery(&doc); err != nil {
		return Discovery{}, err
	}

	c.mu.Lock()
	c.discovery = &doc
	c.discoveryAt = now
	c.mu.Unlock()
	return doc, nil
}

func (c *Client) validateDiscovery(doc *Discovery) error {
	if strings.TrimRight(strings.TrimSpace(doc.Issuer), "/") != c.issuer {
		return fmt.Errorf("OIDC 发现文档 issuer 不匹配: %q", doc.Issuer)
	}
	for name, raw := range map[string]string{
		"authorization_endpoint": doc.AuthorizationEndpoint,
		"token_endpoint":         doc.TokenEndpoint,
		"userinfo_endpoint":      doc.UserinfoEndpoint,
		"jwks_uri":               doc.JWKSURI,
	} {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.EqualFold(u.Host, c.issuerURL.Host) || u.Scheme != c.issuerURL.Scheme {
			return fmt.Errorf("OIDC 发现文档 %s 无效: %q", name, raw)
		}
	}
	if len(doc.ResponseTypesSupported) > 0 && !slices.Contains(doc.ResponseTypesSupported, "code") {
		return errors.New("OIDC 服务未声明支持授权码模式")
	}
	if len(doc.IDTokenAlgorithms) > 0 && !slices.Contains(doc.IDTokenAlgorithms, "RS256") {
		return errors.New("OIDC 服务未声明支持 RS256 签名的 id_token")
	}
	return nil
}

// AuthCodeURL 返回授权端点跳转地址（response_type=code）。
func (c *Client) AuthCodeURL(ctx context.Context, redirectURI, state string) (string, error) {
	doc, err := c.Discover(ctx)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(doc.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("解析 authorization_endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", c.scopes)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	// OAA 发现文档给的是后端发码接口 /v2/oauth/authorize。
	// 浏览器先进 OAA 登录页：已登录会自动跳到 redirect（前端授权页 /user/oauth），
	// 未登录或浏览器里留着失效会话时显示登录表单，避免直接进授权页卡在“获取当前登录账号信息失败”。
	if strings.TrimRight(u.Path, "/") == "/v2/oauth/authorize" {
		login := *u
		login.Path = "/auth"
		login.RawPath = ""
		login.RawQuery = url.Values{"redirect": {"/user/oauth?" + u.RawQuery}}.Encode()
		return login.String(), nil
	}
	return u.String(), nil
}

// Exchange 用授权码在服务端换取 token（client_secret_basic）。
func (c *Client) Exchange(ctx context.Context, code, redirectURI string) (TokenResponse, error) {
	doc, err := c.Discover(ctx)
	if err != nil {
		return TokenResponse{}, err
	}
	form := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirectURI},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, doc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, fmt.Errorf("创建 OIDC 换 token 请求: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(c.clientID, c.clientSecret)
	resp, err := c.http.Do(req)
	if err != nil {
		return TokenResponse{}, fmt.Errorf("请求 OIDC token 端点失败: %w", err)
	}
	raw, err := readLimited(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return TokenResponse{}, fmt.Errorf("读取 OIDC token 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return TokenResponse{}, oauthError(resp.StatusCode, raw)
	}
	var out TokenResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return TokenResponse{}, errors.New("OIDC token 响应不是合法 JSON")
	}
	if out.AccessToken == "" {
		return TokenResponse{}, errors.New("OIDC token 响应缺少 access_token")
	}
	if out.TokenType != "" && !strings.EqualFold(out.TokenType, "Bearer") {
		return TokenResponse{}, fmt.Errorf("不支持的 token_type: %q", out.TokenType)
	}
	if out.IDToken == "" {
		return TokenResponse{}, errors.New("OIDC token 响应缺少 id_token")
	}
	return out, nil
}

// VerifyIDToken 校验 RS256 签名、iss、aud、exp、iat 与 sub。
func (c *Client) VerifyIDToken(ctx context.Context, raw string) (IDTokenClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return IDTokenClaims{}, fmt.Errorf("%w: 不是合法的 JWT", ErrTokenInvalid)
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: header 解码失败", ErrTokenInvalid)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: header 不是合法 JSON", ErrTokenInvalid)
	}
	if header.Alg != "RS256" {
		return IDTokenClaims{}, fmt.Errorf("%w: 不支持的签名算法 %q", ErrTokenInvalid, header.Alg)
	}
	if header.Kid == "" {
		return IDTokenClaims{}, fmt.Errorf("%w: 缺少 kid", ErrTokenInvalid)
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: payload 解码失败", ErrTokenInvalid)
	}
	var claims IDTokenClaims
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: payload 不是合法 JSON", ErrTokenInvalid)
	}

	pub, err := c.signingKey(ctx, header.Kid)
	if err != nil {
		return IDTokenClaims{}, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: 签名解码失败", ErrTokenInvalid)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
		return IDTokenClaims{}, fmt.Errorf("%w: 签名校验失败", ErrTokenInvalid)
	}

	now := c.now()
	leeway := int64(clockLeeway.Seconds())
	if claims.Issuer != c.issuer {
		return IDTokenClaims{}, fmt.Errorf("%w: iss 不匹配", ErrTokenInvalid)
	}
	if !claims.Audience.Contains(c.clientID) {
		return IDTokenClaims{}, fmt.Errorf("%w: aud 不包含本客户端", ErrTokenInvalid)
	}
	if claims.Subject == "" {
		return IDTokenClaims{}, fmt.Errorf("%w: 缺少 sub", ErrTokenInvalid)
	}
	if claims.Expiry <= 0 || now.Unix()-leeway >= claims.Expiry {
		return IDTokenClaims{}, fmt.Errorf("%w: 已过期", ErrTokenInvalid)
	}
	if claims.IssuedAt > now.Unix()+leeway {
		return IDTokenClaims{}, fmt.Errorf("%w: iat 晚于当前时间", ErrTokenInvalid)
	}
	return claims, nil
}

func (c *Client) signingKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	now := c.now()
	c.mu.Lock()
	if c.keys != nil && now.Before(c.keysAt.Add(jwksTTL)) {
		if key, ok := c.keys[kid]; ok {
			c.mu.Unlock()
			return key, nil
		}
	}
	c.mu.Unlock()

	doc, err := c.Discover(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := c.fetchJWKS(ctx, doc.JWKSURI)
	if err != nil {
		return nil, err
	}
	key, ok := keys[kid]
	if !ok {
		return nil, fmt.Errorf("%w: JWKS 中找不到 kid=%q 的签名公钥", ErrTokenInvalid, kid)
	}
	c.mu.Lock()
	c.keys = keys
	c.keysAt = now
	c.mu.Unlock()
	return key, nil
}

func (c *Client) fetchJWKS(ctx context.Context, jwksURI string) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURI, nil)
	if err != nil {
		return nil, fmt.Errorf("创建 JWKS 请求: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 JWKS 失败: %w", err)
	}
	raw, err := readLimited(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("读取 JWKS 失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS 返回 HTTP %d", resp.StatusCode)
	}
	var doc jwksDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, errors.New("JWKS 不是合法 JSON")
	}
	keys := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, item := range doc.Keys {
		if item.Kty != "RSA" || item.Kid == "" {
			continue
		}
		if item.Use != "" && item.Use != "sig" {
			continue
		}
		if item.Alg != "" && item.Alg != "RS256" {
			continue
		}
		pub, err := parseRSAPublicKey(item.N, item.E)
		if err != nil {
			continue
		}
		keys[item.Kid] = pub
	}
	return keys, nil
}

func parseRSAPublicKey(nEnc, eEnc string) (*rsa.PublicKey, error) {
	nBytes, err := base64.RawURLEncoding.DecodeString(nEnc)
	if err != nil || len(nBytes) == 0 {
		return nil, errors.New("JWK n 无效")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eEnc)
	if err != nil || len(eBytes) == 0 {
		return nil, errors.New("JWK e 无效")
	}
	n := new(big.Int).SetBytes(nBytes)
	e := new(big.Int).SetBytes(eBytes)
	if n.BitLen() < minRSAKeyBits {
		return nil, errors.New("JWK 模长过短")
	}
	if !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 {
		return nil, errors.New("JWK e 超出范围")
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

// UserInfo 用 access_token 读取用户资料。
func (c *Client) UserInfo(ctx context.Context, accessToken string) (UserInfo, error) {
	doc, err := c.Discover(ctx)
	if err != nil {
		return UserInfo{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, doc.UserinfoEndpoint, nil)
	if err != nil {
		return UserInfo{}, fmt.Errorf("创建 userinfo 请求: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return UserInfo{}, fmt.Errorf("请求 userinfo 失败: %w", err)
	}
	raw, err := readLimited(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return UserInfo{}, fmt.Errorf("读取 userinfo 失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return UserInfo{}, oauthError(resp.StatusCode, raw)
	}
	var info UserInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return UserInfo{}, errors.New("userinfo 不是合法 JSON")
	}
	if info.Sub == "" {
		return UserInfo{}, errors.New("userinfo 缺少 sub")
	}
	return info, nil
}

func readLimited(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, maxBodyBytes))
}

func oauthError(status int, raw []byte) error {
	var body struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && (body.Error != "" || body.ErrorDescription != "") {
		return &Error{Status: status, Code: body.Error, Description: body.ErrorDescription}
	}
	return &Error{Status: status, Description: errorSnippet(raw)}
}

func errorSnippet(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "空响应"
	}
	if runes := []rune(text); len(runes) > 200 {
		text = string(runes[:200]) + "…"
	}
	return text
}
