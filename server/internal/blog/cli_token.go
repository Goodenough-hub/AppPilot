package blog

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

// CLI 个人令牌（PAT）：fbt_ + 32 字节随机数的 base64url（无填充，43 字符）。
// 前缀便于肉眼识别与密钥扫描；库里只存 sha256(token)，256 位熵无需 bcrypt。
const (
	cliTokenPrefix     = "fbt_"
	cliTokenRandBytes  = 32
	cliTokenHintLen    = 8 // hint 取随机部分前 8 位
	cliTokenNameMaxLen = 64
	authViaCli         = "cli"
)

// generateCliToken 生成新令牌明文。
func generateCliToken() (string, error) {
	b := make([]byte, cliTokenRandBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return cliTokenPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// hashCliToken 返回 sha256(token) 的十六进制，作为 token_hash 存库与查找。
func hashCliToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// cliTokenHint 返回列表展示用的前缀，如 "fbt_Ab3x9Kq2"。
func cliTokenHint(token string) string {
	n := len(cliTokenPrefix) + cliTokenHintLen
	if len(token) < n {
		return token
	}
	return token[:n]
}

// normalizeCliTokenName 去除首尾空白并校验 1–64 字符（按 rune 计，与 VARCHAR(64) 一致）。
func normalizeCliTokenName(name string) (string, bool) {
	name = strings.TrimSpace(name)
	n := utf8.RuneCountInString(name)
	return name, n >= 1 && n <= cliTokenNameMaxLen
}

// cliOnly 要求当前请求经 CLI 个人令牌鉴权，否则 400（/cli/* 仅供 CLI 使用）。
func cliOnly() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !isCliAuth(c) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "仅接受 CLI 令牌"})
			return
		}
		c.Next()
	}
}

// blogCliTokenID 取 PAT 分支注入的当前令牌 ID。
func blogCliTokenID(c *gin.Context) int64 {
	v, _ := c.Get("blogCliTokenID")
	id, _ := v.(int64)
	return id
}

// ==================== 令牌管理（Studio，仅 JWT） ====================

func (h *Handler) listCliTokens(c *gin.Context) {
	tokens, err := h.repo.ListCliTokens(blogUserID(c))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, tokens)
}

// createCliToken 新建令牌；明文 token 只在此响应中返回一次。
func (h *Handler) createCliToken(c *gin.Context) {
	var req CreateCliTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	name, ok := normalizeCliTokenName(req.Name)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "设备名需为 1–64 个字符"})
		return
	}
	token, err := generateCliToken()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	uid := blogUserID(c)
	t, err := h.repo.CreateCliToken(uid, name, hashCliToken(token), cliTokenHint(token))
	if err != nil {
		if errors.Is(err, ErrCliTokenNameExists) {
			c.JSON(http.StatusConflict, gin.H{"error": "同名设备的令牌已存在"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	_ = h.repo.InsertAudit(int64Ptr(uid), "cli_token_create", t.Name)
	c.JSON(http.StatusCreated, gin.H{
		"id":        encodeID(t.ID),
		"name":      t.Name,
		"token":     token,
		"tokenHint": t.TokenHint,
		"createdAt": t.CreatedAt,
	})
}

// revokeCliToken 吊销本人的令牌；不存在、非本人或已吊销 → 404。
func (h *Handler) revokeCliToken(c *gin.Context) {
	id, ok := parseIDParam(c, "id")
	if !ok {
		return
	}
	h.revokeAndRespond(c, id)
}

// ==================== CLI 专用（仅 PAT） ====================

func (h *Handler) cliWhoami(c *gin.Context) {
	uid := blogUserID(c)
	t, err := h.repo.GetActiveCliToken(uid, blogCliTokenID(c))
	if err != nil {
		if errors.Is(err, ErrCliTokenNotFound) {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid token"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"username":  c.GetString("blogUsername"),
		"tokenId":   encodeID(t.ID),
		"tokenName": t.Name,
		"isAdmin":   h.isAdminUser(c),
	})
}

// cliLogout 吊销当前请求所用的令牌。
func (h *Handler) cliLogout(c *gin.Context) {
	h.revokeAndRespond(c, blogCliTokenID(c))
}

func (h *Handler) revokeAndRespond(c *gin.Context, id int64) {
	uid := blogUserID(c)
	t, err := h.repo.RevokeCliToken(uid, id)
	if err != nil {
		if errors.Is(err, ErrCliTokenNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "token not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	_ = h.repo.InsertAudit(int64Ptr(uid), "cli_token_revoke", t.Name)
	c.Status(http.StatusNoContent)
}
