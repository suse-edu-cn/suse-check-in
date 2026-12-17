package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"suse-checkin/internal/config"
	"suse-checkin/internal/oaa"
	"suse-checkin/internal/store"
)

const (
	oidcStateCookie   = "checkin_oidc_state"
	sessionCookieName = "checkin_session"
	oidcStateTTL      = 5 * time.Minute
	oidcStatePath     = "/api/auth/oidc"
)

type oidcState struct {
	State       string `json:"state"`
	RedirectURI string `json:"redirect_uri"`
}

func randomToken(size int) (string, error) {
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) sessionTTL() time.Duration {
	if s.cfg.OIDC.SessionTTL > 0 {
		return s.cfg.OIDC.SessionTTL
	}
	return config.DefaultSessionTTL
}

// secureRequest 判断浏览器一侧是否走 HTTPS；反向代理终止 TLS 时看 X-Forwarded-Proto。
func secureRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) oidcRedirectURI(r *http.Request) string {
	if s.cfg.OIDC.RedirectURL != "" {
		return s.cfg.OIDC.RedirectURL
	}
	scheme := "http"
	if secureRequest(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/api/auth/oidc/callback"
}

func (s *Server) setCookie(w http.ResponseWriter, r *http.Request, cookie *http.Cookie) {
	if secureRequest(r) {
		cookie.Secure = true
	}
	http.SetCookie(w, cookie)
}

func (s *Server) clearCookie(w http.ResponseWriter, r *http.Request, name, path string) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     path,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
		HttpOnly: true,
		Secure:   secureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		writeError(w, http.StatusNotFound, "未启用 OIDC 登录")
		return
	}
	state, err := randomToken(32)
	if err != nil {
		s.logger.Printf("[server] 生成 OIDC state 失败: %v", err)
		writeError(w, http.StatusInternalServerError, "生成登录状态失败")
		return
	}
	redirectURI := s.oidcRedirectURI(r)
	ctx, cancel := s.oaaContext(r)
	authURL, err := s.oidc.AuthCodeURL(ctx, redirectURI, state)
	cancel()
	if err != nil {
		s.logger.Printf("[server] 构造 OIDC 授权地址失败: %v", err)
		writeError(w, http.StatusBadGateway, "OIDC 登录服务暂不可用")
		return
	}
	payload, err := json.Marshal(oidcState{State: state, RedirectURI: redirectURI})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "生成登录状态失败")
		return
	}
	s.setCookie(w, r, &http.Cookie{
		Name:     oidcStateCookie,
		Value:    base64.RawURLEncoding.EncodeToString(payload),
		Path:     oidcStatePath,
		MaxAge:   int(oidcStateTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		writeError(w, http.StatusNotFound, "未启用 OIDC 登录")
		return
	}
	q := r.URL.Query()
	if providerErr := strings.TrimSpace(q.Get("error")); providerErr != "" {
		code := "provider_error"
		if providerErr == "access_denied" {
			code = "denied"
		}
		s.oidcFail(w, r, code, "授权端点返回错误: "+providerErr+" "+q.Get("error_description"))
		return
	}
	state, ok := s.readOIDCState(r)
	if !ok || q.Get("state") == "" || subtle.ConstantTimeCompare([]byte(state.State), []byte(q.Get("state"))) != 1 {
		s.oidcFail(w, r, "state_invalid", "state 缺失或不匹配")
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		s.oidcFail(w, r, "code_missing", "回调缺少 code")
		return
	}

	ctx, cancel := s.oaaContext(r)
	tokens, err := s.oidc.Exchange(ctx, code, state.RedirectURI)
	if err != nil {
		cancel()
		s.oidcFail(w, r, "exchange_failed", "换取 token 失败: "+err.Error())
		return
	}
	claims, err := s.oidc.VerifyIDToken(ctx, tokens.IDToken)
	if err != nil {
		cancel()
		s.oidcFail(w, r, "token_invalid", "校验 id_token 失败: "+err.Error())
		return
	}
	ownerID, err := strconv.ParseUint(claims.Subject, 10, 64)
	if err != nil || ownerID == 0 {
		cancel()
		s.oidcFail(w, r, "profile_invalid", "id_token 的 sub 不是有效的 OAA 用户 ID")
		return
	}
	info, err := s.oidc.UserInfo(ctx, tokens.AccessToken)
	cancel()
	if err != nil {
		s.oidcFail(w, r, "userinfo_failed", "读取用户资料失败: "+err.Error())
		return
	}
	if info.Sub != claims.Subject {
		s.oidcFail(w, r, "profile_invalid", "userinfo 的 sub 与 id_token 不一致")
		return
	}

	user := oaa.User{
		UserID:     ownerID,
		StudentID:  firstNonEmpty(info.StudentID, claims.StudentID),
		Username:   firstNonEmpty(info.PreferredUsername, claims.PreferredUsername),
		Name:       firstNonEmpty(info.Name, claims.Name),
		Email:      firstNonEmpty(info.Email, claims.Email),
		Department: info.Department,
		Role:       info.Role,
		RoleLevel:  info.Level,
	}
	if info.Picture != "" {
		user.Avatar.URL = info.Picture
	}

	sessionToken, err := randomToken(32)
	if err != nil {
		s.oidcFail(w, r, "session_failed", "生成会话令牌失败")
		return
	}
	ttl := s.sessionTTL()
	expiresAt := time.Now().Add(ttl)
	if err := s.st.CreateSession(hashSessionToken(sessionToken), ownerID, user, expiresAt); err != nil {
		s.oidcFail(w, r, "session_failed", "保存会话失败: "+err.Error())
		return
	}
	s.clearCookie(w, r, oidcStateCookie, oidcStatePath)
	s.setCookie(w, r, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionToken,
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		Expires:  expiresAt,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	s.logger.Printf("[server] OIDC 登录成功: user_id=%d student_id=%s", user.UserID, user.StudentID)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) readOIDCState(r *http.Request) (oidcState, bool) {
	cookie, err := r.Cookie(oidcStateCookie)
	if err != nil || cookie.Value == "" {
		return oidcState{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return oidcState{}, false
	}
	var state oidcState
	if err := json.Unmarshal(raw, &state); err != nil || state.State == "" || state.RedirectURI == "" {
		return oidcState{}, false
	}
	return state, true
}

func (s *Server) oidcFail(w http.ResponseWriter, r *http.Request, code, detail string) {
	s.logger.Printf("[server] OIDC 登录失败（%s）: %s", code, detail)
	s.clearCookie(w, r, oidcStateCookie, oidcStatePath)
	http.Redirect(w, r, "/?auth_error="+url.QueryEscape(code), http.StatusFound)
}

// sessionUser 从会话 Cookie 读取当前用户；Cookie 缺失、过期或不存在都当作未登录。
func (s *Server) sessionUser(r *http.Request) (oaa.User, bool, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil || cookie.Value == "" {
		return oaa.User{}, false, nil
	}
	sess, err := s.st.GetSession(hashSessionToken(cookie.Value), time.Now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return oaa.User{}, false, nil
		}
		return oaa.User{}, false, err
	}
	return sess.User, true, nil
}

// revokeSession 删除当前请求携带的会话并清掉 Cookie，供登出复用。
func (s *Server) revokeSession(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		if err := s.st.DeleteSession(hashSessionToken(cookie.Value)); err != nil {
			s.logger.Printf("[server] 删除会话失败: %v", err)
		}
	}
	s.clearCookie(w, r, sessionCookieName, "/")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
