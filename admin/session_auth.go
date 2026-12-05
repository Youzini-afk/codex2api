package admin

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/codex2api/security"
	"github.com/gin-gonic/gin"
)

const (
	adminSessionCookieName      = "codex2api_admin_session"
	adminSessionTTL             = 24 * time.Hour
	adminSessionCleanupInterval = 10 * time.Minute
)

type adminSessionStore struct {
	mu       sync.Mutex
	sessions map[string]adminSession
}

type adminSession struct {
	expiresAt         time.Time
	secretFingerprint [sha256.Size]byte
}

func newAdminSessionStore() *adminSessionStore {
	store := &adminSessionStore{
		sessions: make(map[string]adminSession),
	}
	go store.cleanupLoop()
	return store
}

func (s *adminSessionStore) Create(adminSecret string) (string, time.Time, error) {
	token, err := adminRandomHex(32)
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := time.Now().Add(adminSessionTTL)
	session := adminSession{
		expiresAt:         expiresAt,
		secretFingerprint: adminSessionSecretFingerprint(token, adminSecret),
	}

	s.mu.Lock()
	s.sessions[token] = session
	s.mu.Unlock()

	return token, expiresAt, nil
}

func (s *adminSessionStore) Validate(token, adminSecret string) (time.Time, bool) {
	if s == nil || strings.TrimSpace(token) == "" || adminSecret == "" {
		return time.Time{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	session, ok := s.sessions[token]
	if !ok {
		return time.Time{}, false
	}
	if time.Now().After(session.expiresAt) {
		delete(s.sessions, token)
		return time.Time{}, false
	}
	currentFingerprint := adminSessionSecretFingerprint(token, adminSecret)
	if !hmac.Equal(session.secretFingerprint[:], currentFingerprint[:]) {
		delete(s.sessions, token)
		return time.Time{}, false
	}
	return session.expiresAt, true
}

func (s *adminSessionStore) Delete(token string) {
	if s == nil || strings.TrimSpace(token) == "" {
		return
	}
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
}

func (s *adminSessionStore) Clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.sessions = make(map[string]adminSession)
	s.mu.Unlock()
}

func (s *adminSessionStore) cleanupLoop() {
	ticker := time.NewTicker(adminSessionCleanupInterval)
	defer ticker.Stop()

	for range ticker.C {
		now := time.Now()
		s.mu.Lock()
		for token, session := range s.sessions {
			if now.After(session.expiresAt) {
				delete(s.sessions, token)
			}
		}
		s.mu.Unlock()
	}
}

func adminSessionSecretFingerprint(token, adminSecret string) [sha256.Size]byte {
	mac := hmac.New(sha256.New, []byte(adminSecret))
	_, _ = mac.Write([]byte(token))
	var fingerprint [sha256.Size]byte
	copy(fingerprint[:], mac.Sum(nil))
	return fingerprint
}

func adminRandomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

type adminSessionStatusResponse struct {
	AuthRequired    bool   `json:"auth_required"`
	Authenticated   bool   `json:"authenticated"`
	AdminAuthSource string `json:"admin_auth_source"`
	AuthMethod      string `json:"auth_method"`
	ExpiresAt       string `json:"expires_at,omitempty"`
}

func (h *Handler) authorizeAdminRequest(c *gin.Context) (bool, string, string) {
	adminSecret, source := h.resolveAdminSecret(c.Request.Context())
	if adminSecret == "" {
		return false, source, ""
	}

	if writeAdminAuthRetry(c, h.adminAuthThrottle.retryAfter(c.ClientIP(), time.Now())) {
		return false, source, ""
	}

	method := "header"
	if expiresAt, ok := h.validateAdminSession(c.Request, adminSecret); ok {
		c.Set("admin_session_expires_at", expiresAt.Format(time.RFC3339))
		method = "session"
	} else if !security.SecureCompare(adminKeyCandidate(c), adminSecret) {
		return false, source, ""
	}
	if c.FullPath() == "/api/admin"+accountImportFolderRoute {
		c.Set(accountImportOwnerKey, sha256.Sum256([]byte(adminSecret)))
	}
	return true, source, method
}

func adminKeyCandidate(c *gin.Context) string {
	key := c.GetHeader("X-Admin-Key")
	if key == "" {
		if bearer, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer "); ok {
			key = bearer
		}
	}
	return security.SanitizeInput(key)
}

func (h *Handler) validateAdminSession(r *http.Request, adminSecret string) (time.Time, bool) {
	if h == nil || h.sessionStore == nil || r == nil {
		return time.Time{}, false
	}
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil || cookie == nil {
		return time.Time{}, false
	}
	return h.sessionStore.Validate(security.SanitizeInput(cookie.Value), adminSecret)
}

func (h *Handler) GetAdminSessionStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	authenticated, source, method := h.authorizeAdminRequest(c)
	if c.IsAborted() {
		return
	}
	if authenticated {
		h.adminAuthThrottle.reset(c.ClientIP())
	} else if source != "disabled" && adminKeyCandidate(c) != "" {
		if writeAdminAuthRetry(c, h.adminAuthThrottle.recordFailure(c.ClientIP(), time.Now())) {
			return
		}
	}
	if method == "" {
		method = "none"
	}
	c.JSON(http.StatusOK, adminSessionStatusResponse{
		AuthRequired:    true,
		Authenticated:   authenticated,
		AdminAuthSource: source,
		AuthMethod:      method,
		ExpiresAt:       c.GetString("admin_session_expires_at"),
	})
}

func (h *Handler) LoginAdminSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	var req struct {
		Secret string `json:"secret"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "请求格式错误")
		return
	}

	adminSecret, source := h.resolveAdminSecret(c.Request.Context())
	if adminSecret == "" {
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"error": "管理接口未初始化：ADMIN_SECRET 尚未配置。请先完成首次初始化。",
			"code":  "bootstrap_required",
		})
		return
	}

	if writeAdminAuthRetry(c, h.adminAuthThrottle.retryAfter(c.ClientIP(), time.Now())) {
		return
	}
	secret := security.SanitizeInput(strings.TrimSpace(req.Secret))
	if !security.SecureCompare(secret, adminSecret) {
		security.SecurityAuditLog("ADMIN_LOGIN_FAILED", fmt.Sprintf("ip=%s source=%s", c.ClientIP(), source))
		if writeAdminAuthRetry(c, h.adminAuthThrottle.recordFailure(c.ClientIP(), time.Now())) {
			return
		}
		writeError(c, http.StatusUnauthorized, "管理密钥错误")
		return
	}
	h.adminAuthThrottle.reset(c.ClientIP())
	if h.sessionStore == nil {
		h.sessionStore = newAdminSessionStore()
	}

	token, expiresAt, err := h.sessionStore.Create(adminSecret)
	if err != nil {
		writeError(c, http.StatusInternalServerError, "创建登录会话失败")
		return
	}

	setAdminSessionCookie(c, token, expiresAt)
	security.SecurityAuditLog("ADMIN_LOGIN_SUCCESS", fmt.Sprintf("ip=%s source=%s", c.ClientIP(), source))
	c.JSON(http.StatusOK, adminSessionStatusResponse{
		AuthRequired:    true,
		Authenticated:   true,
		AdminAuthSource: source,
		AuthMethod:      "session",
		ExpiresAt:       expiresAt.Format(time.RFC3339),
	})
}

func (h *Handler) LogoutAdminSession(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	if h.sessionStore != nil {
		if cookie, err := c.Request.Cookie(adminSessionCookieName); err == nil && cookie != nil {
			h.sessionStore.Delete(security.SanitizeInput(cookie.Value))
		}
	}
	clearAdminSessionCookie(c)
	c.JSON(http.StatusOK, gin.H{"message": "已退出登录"})
}

func setAdminSessionCookie(c *gin.Context, token string, expiresAt time.Time) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(c.Request),
		SameSite: http.SameSiteStrictMode,
		Expires:  expiresAt,
		MaxAge:   int(time.Until(expiresAt).Seconds()),
	})
}

func clearAdminSessionCookie(c *gin.Context) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   isSecureRequest(c.Request),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
		Expires:  time.Unix(0, 0),
	})
}

func isSecureRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// writeAdminAuthRetry shares upstream authentication throttling across cookie
// login, header authentication, and the public session status endpoint.
func writeAdminAuthRetry(c *gin.Context, retry time.Duration) bool {
	if retry <= 0 {
		return false
	}
	c.Header("Retry-After", strconv.Itoa(int((retry+time.Second-1)/time.Second)))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "认证失败次数过多，请稍后再试"})
	return true
}
