package blog

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestGenerateCliTokenFormat token 为 fbt_ + 43 字符 base64url（32 字节、无填充），每次不同。
func TestGenerateCliTokenFormat(t *testing.T) {
	a, err := generateCliToken()
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	b, _ := generateCliToken()
	if a == b {
		t.Fatal("两次生成的 token 不应相同")
	}
	if !strings.HasPrefix(a, cliTokenPrefix) {
		t.Fatalf("token = %q, want prefix fbt_", a)
	}
	body := strings.TrimPrefix(a, cliTokenPrefix)
	if len(body) != 43 {
		t.Fatalf("random part len = %d, want 43", len(body))
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) != 32 {
		t.Fatalf("random part 应为 32 字节 base64url：len=%d err=%v", len(raw), err)
	}
}

// TestHashAndHintCliToken 哈希为 sha256 十六进制；hint 为 fbt_ + 随机部分前 8 位。
func TestHashAndHintCliToken(t *testing.T) {
	tok := "fbt_Ab3x9Kq2ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"
	sum := sha256.Sum256([]byte(tok))
	if got := hashCliToken(tok); got != hex.EncodeToString(sum[:]) || len(got) != 64 {
		t.Fatalf("hash = %q", got)
	}
	if got := cliTokenHint(tok); got != "fbt_Ab3x9Kq2" {
		t.Fatalf("hint = %q, want fbt_Ab3x9Kq2", got)
	}
}

// TestNormalizeCliTokenName 设备名去首尾空白后 1–64 字符（按字符计，中文算 1 个）。
func TestNormalizeCliTokenName(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"MacBook-Pro", "MacBook-Pro", true},
		{"  工作电脑  ", "工作电脑", true},
		{"", "", false},
		{"   ", "", false},
		{strings.Repeat("a", 64), strings.Repeat("a", 64), true},
		{strings.Repeat("a", 65), "", false},
		{strings.Repeat("中", 64), strings.Repeat("中", 64), true},
	}
	for _, tc := range cases {
		got, ok := normalizeCliTokenName(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("normalize(%q) = (%q,%v), want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// TestValidMediaSHA 只接受 64 位小写十六进制。
func TestValidMediaSHA(t *testing.T) {
	good := strings.Repeat("ab12", 16)
	cases := map[string]bool{
		good:                    true,
		strings.ToUpper(good):   false,
		good[:63]:               false,
		good + "0":              false,
		strings.Repeat("g", 64): false,
		"../" + good[:61]:       false,
		"":                      false,
	}
	for in, want := range cases {
		if got := validMediaSHA(in); got != want {
			t.Errorf("validMediaSHA(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestAssetExt 扩展名按 MIME 推断：GIF 不再落盘为 .webp。
func TestAssetExt(t *testing.T) {
	cases := map[string]string{
		"image/png":  ".png",
		"image/jpeg": ".jpg",
		"image/gif":  ".gif",
		"image/webp": ".webp",
	}
	for mime, want := range cases {
		if got := assetExt(mime); got != want {
			t.Errorf("assetExt(%s) = %s, want %s", mime, got, want)
		}
	}
}

// runAuthViaMiddleware 用给定 blogAuthVia 跑一遍中间件，返回状态码。
func runAuthViaMiddleware(mw gin.HandlerFunc, via string) int {
	w := httptest.NewRecorder()
	_, r := gin.CreateTestContext(w)
	r.GET("/", func(c *gin.Context) {
		if via != "" {
			c.Set("blogAuthVia", via)
		}
		c.Next()
	}, mw, func(c *gin.Context) { c.Status(http.StatusOK) })
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	return w.Code
}

// TestJwtOnlyAndCliOnly jwtOnly 拒绝 CLI 令牌（403）；cliOnly 拒绝 JWT（400）。
func TestJwtOnlyAndCliOnly(t *testing.T) {
	if got := runAuthViaMiddleware(jwtOnly(), authViaCli); got != http.StatusForbidden {
		t.Errorf("jwtOnly + cli = %d, want 403", got)
	}
	if got := runAuthViaMiddleware(jwtOnly(), ""); got != http.StatusOK {
		t.Errorf("jwtOnly + jwt = %d, want 200", got)
	}
	if got := runAuthViaMiddleware(cliOnly(), ""); got != http.StatusBadRequest {
		t.Errorf("cliOnly + jwt = %d, want 400", got)
	}
	if got := runAuthViaMiddleware(cliOnly(), authViaCli); got != http.StatusOK {
		t.Errorf("cliOnly + cli = %d, want 200", got)
	}
}
