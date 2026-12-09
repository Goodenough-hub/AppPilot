package blog

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// cookie 名：
//   - fluxblog_token：httpOnly，承载 JWT。SSR 私有页服务端读取后转发给 Go 私有 API。
//   - fluxblog_session：非 httpOnly，仅前端 JS 判断登录态（避免 JS 读 token 造成 XSS 泄露）。
const (
	blogTokenCookie   = "fluxblog_token"
	blogSessionCookie = "fluxblog_session"
	blogCookieMaxAge  = int(RefreshGraceTTL / time.Second)
)

// requestToken 取请求中的 blog 凭据（JWT 或 fbt_ 开头的 CLI 个人令牌）：
// 优先 Authorization: Bearer，回退 cookie。Bearer 供 SSR 私有页转发、CLI 与脚本调试使用。
func requestToken(c *gin.Context) string {
	if header := c.GetHeader("Authorization"); header != "" {
		if parts := strings.SplitN(header, " ", 2); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return parts[1]
		}
	}
	if v, err := c.Cookie(blogTokenCookie); err == nil && v != "" {
		return v
	}
	return ""
}

// isSecureRequest 判断是否 HTTPS（生产 nginx 终止 TLS，靠 X-Forwarded-Proto）。
// dev（http://localhost）返回 false，Secure cookie 才能写入浏览器。
func isSecureRequest(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	return strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

// SetSessionCookies 写入 token（httpOnly）与 session（JS 可读）两个 cookie。
// SameSite=Lax 缓解 CSRF；变更接口仅接受 application/json 进一步兜底。
// 导出供 admin SSO 端点复用，避免在 admin 包重写 cookie 逻辑造成漂移。
func SetSessionCookies(c *gin.Context, token string) {
	secure := isSecureRequest(c)
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(blogTokenCookie, token, blogCookieMaxAge, "/", "", secure, true)
	c.SetCookie(blogSessionCookie, "1", blogCookieMaxAge, "/", "", secure, false)
}

// ClearSessionCookies 清除两个 cookie（注销）。
func ClearSessionCookies(c *gin.Context) {
	secure := isSecureRequest(c)
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(blogTokenCookie, "", -1, "/", "", secure, true)
	c.SetCookie(blogSessionCookie, "", -1, "/", "", secure, false)
}

// AuthRequired 是 FluxBlog 独立鉴权中间件，与 finflow/admin 的
// middleware.AuthRequired 体系隔离：
//   - 用 blog JWT（iss=apppilot/aud=fluxblog）而非主 JWTSecret
//   - token 来源：Authorization: Bearer 或 fluxblog_token cookie
//   - 每次请求都查库校验账号 is_enabled 与 token_version
//   - 软删除/停用账号令牌立即失效（token_version 已递增）
//   - fbt_ 前缀走 CLI 个人令牌（PAT）分支，见 authenticateCliToken
//
// 失败一律 401（停用也按 401，避免泄露账号状态）。
func AuthRequired(repo *Repository, secret string) gin.HandlerFunc {
	return func(c *gin.Context) {
		token := requestToken(c)
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing token"})
			return
		}
		if strings.HasPrefix(token, cliTokenPrefix) {
			authenticateCliToken(c, repo, token)
			return
		}
		claims, err := ParseToken(token, secret)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		u, err := repo.FindActiveByID(claims.UserID)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		if !u.IsEnabled || u.TokenVersion != claims.TokenVersion {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		c.Set("blogUserID", u.ID)
		c.Set("blogUsername", u.Username)
		c.Next()
	}
}

// authenticateCliToken 是 PAT 分支：sha256 查未吊销令牌 → 账号存在且启用 →
// 注入用户身份与 blogAuthVia=cli、blogCliTokenID，并节流记录使用时间与 IP。
// PAT 不参与 token_version 比较：改密码不影响 CLI 令牌，停用/软删除账号在此直接失效。
func authenticateCliToken(c *gin.Context, repo *Repository, token string) {
	t, err := repo.FindActiveCliTokenByHash(hashCliToken(token))
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}
	u, err := repo.FindActiveByID(t.UserID)
	if err != nil || !u.IsEnabled {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
		return
	}
	c.Set("blogUserID", u.ID)
	c.Set("blogUsername", u.Username)
	c.Set("blogAuthVia", authViaCli)
	c.Set("blogCliTokenID", t.ID)
	ip := c.ClientIP()
	if len(ip) > 64 {
		ip = ip[:64]
	}
	// 使用记录仅供展示，写失败不影响本次请求。
	_ = repo.TouchCliToken(t.ID, ip)
	c.Next()
}

// isCliAuth 判断当前请求是否经 CLI 个人令牌鉴权。
func isCliAuth(c *gin.Context) bool {
	return c.GetString("blogAuthVia") == authViaCli
}

// jwtOnly 拒绝 CLI 个人令牌（403），用于令牌管理接口：CLI 令牌不能管理令牌。
func jwtOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		if isCliAuth(c) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "CLI 令牌不能管理令牌"})
			return
		}
		c.Next()
	}
}
