package blog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// fakeAdminVerifier 把指定用户名视为 admin，其余返回错误（adminOnlyGuard → 403）。
type fakeAdminVerifier map[string]bool

func (f fakeAdminVerifier) FindAdminCredentials(username string) (int64, string, error) {
	if f[username] {
		return 1, "", nil
	}
	return 0, "", errors.New("not admin")
}

// apiEnv 是挂好全部 blog 路由的测试服务，blogtester 为 admin。
type apiEnv struct {
	router *gin.Engine
	repo   *Repository
	uid    int64
	jwt    string
	dir    string
}

func newAPIEnv(t *testing.T) *apiEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pg := testDSN(t)
	t.Cleanup(func() { pg.Close() })
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	u, err := repo.FindActiveByID(uid)
	if err != nil {
		t.Fatalf("find user: %v", err)
	}
	tok, _, err := GenerateToken(u, testSecret)
	if err != nil {
		t.Fatalf("jwt: %v", err)
	}
	dir := t.TempDir()
	r := gin.New()
	NewHandler(repo, testSecret, dir, fakeAdminVerifier{"blogtester": true}).Register(r.Group("/api/v1/blog"))
	return &apiEnv{router: r, repo: repo, uid: uid, jwt: tok, dir: dir}
}

func (e *apiEnv) do(method, path, token string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/blog"+path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func (e *apiEnv) doJSON(method, path, token string, body any) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	return e.do(method, path, token, rd, "application/json")
}

// createToken 用 JWT 新建 CLI 令牌，返回响应体。
func (e *apiEnv) createToken(t *testing.T, name string) map[string]any {
	t.Helper()
	w := e.doJSON(http.MethodPost, "/cli-tokens", e.jwt, map[string]string{"name": name})
	if w.Code != http.StatusCreated {
		t.Fatalf("create token = %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// TestCliTokenAuth PAT 访问 /drafts 200；不存在、已吊销、账号停用 → 401；
// 改密码（token_version 递增）只使 JWT 失效，PAT 不受影响。
func TestCliTokenAuth(t *testing.T) {
	e := newAPIEnv(t)
	created := e.createToken(t, "MacBook-Pro")
	pat, _ := created["token"].(string)

	if w := e.doJSON(http.MethodGet, "/drafts", pat, nil); w.Code != http.StatusOK {
		t.Fatalf("PAT /drafts = %d, want 200", w.Code)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", e.jwt, nil); w.Code != http.StatusOK {
		t.Fatalf("JWT /drafts = %d, want 200", w.Code)
	}
	fake, _ := generateCliToken()
	if w := e.doJSON(http.MethodGet, "/drafts", fake, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unknown PAT = %d, want 401", w.Code)
	}

	// 改密码：JWT 失效（原行为），PAT 仍可用。
	if err := e.repo.UpdatePassword(e.uid, "newpass123"); err != nil {
		t.Fatalf("update password: %v", err)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", e.jwt, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("JWT after password change = %d, want 401", w.Code)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", pat, nil); w.Code != http.StatusOK {
		t.Fatalf("PAT after password change = %d, want 200", w.Code)
	}

	// 停用账号 → PAT 401；重新启用恢复。
	disabled, enabled := false, true
	if _, err := e.repo.UpdateProfile(e.uid, nil, &disabled); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", pat, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("PAT of disabled user = %d, want 401", w.Code)
	}
	if _, err := e.repo.UpdateProfile(e.uid, nil, &enabled); err != nil {
		t.Fatalf("enable: %v", err)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", pat, nil); w.Code != http.StatusOK {
		t.Fatalf("PAT after re-enable = %d, want 200", w.Code)
	}

	// 吊销 → 401。
	if _, err := e.repo.RevokeCliToken(e.uid, mustParseID(t, created["id"])); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if w := e.doJSON(http.MethodGet, "/drafts", pat, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked PAT = %d, want 401", w.Code)
	}
}

func mustParseID(t *testing.T, v any) int64 {
	t.Helper()
	s, _ := v.(string)
	var id int64
	if err := json.Unmarshal([]byte(s), &id); err != nil || s == "" {
		t.Fatalf("id %v 应为十进制字符串", v)
	}
	return id
}

// TestCliTokenManagement 明文只在创建时返回一次、库里只有哈希；同名 409、吊销后可重建；
// 只能吊销本人的；PAT 调 /cli-tokens → 403。
func TestCliTokenManagement(t *testing.T) {
	e := newAPIEnv(t)
	created := e.createToken(t, "mac")
	pat, _ := created["token"].(string)
	if !strings.HasPrefix(pat, cliTokenPrefix) || len(pat) != len(cliTokenPrefix)+43 {
		t.Fatalf("token = %q", pat)
	}
	if created["tokenHint"] != pat[:12] {
		t.Fatalf("tokenHint = %v, want %s", created["tokenHint"], pat[:12])
	}
	id := mustParseID(t, created["id"])

	// 库里只有哈希。
	var storedHash, storedHint string
	if err := e.repo.db.QueryRow(`SELECT token_hash, token_hint FROM blog_cli_tokens WHERE id = $1`, id).
		Scan(&storedHash, &storedHint); err != nil {
		t.Fatalf("read row: %v", err)
	}
	sum := sha256.Sum256([]byte(pat))
	if storedHash != hex.EncodeToString(sum[:]) || storedHint != pat[:12] {
		t.Fatalf("stored hash/hint mismatch: %s %s", storedHash, storedHint)
	}

	// 列表不含明文。
	w := e.doJSON(http.MethodGet, "/cli-tokens", e.jwt, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d", w.Code)
	}
	if strings.Contains(w.Body.String(), pat) || strings.Contains(w.Body.String(), `"token"`) {
		t.Fatalf("list 不应包含明文 token: %s", w.Body.String())
	}
	var list []map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if len(list) != 1 || list[0]["name"] != "mac" || list[0]["lastUsedAt"] != nil {
		t.Fatalf("list = %+v", list)
	}
	if _, ok := list[0]["id"].(string); !ok {
		t.Fatalf("list id 应为字符串: %+v", list[0])
	}

	// 名称校验与同名冲突。
	if w := e.doJSON(http.MethodPost, "/cli-tokens", e.jwt, map[string]string{"name": "  "}); w.Code != http.StatusBadRequest {
		t.Fatalf("blank name = %d, want 400", w.Code)
	}
	if w := e.doJSON(http.MethodPost, "/cli-tokens", e.jwt, map[string]string{"name": "mac"}); w.Code != http.StatusConflict {
		t.Fatalf("duplicate name = %d, want 409", w.Code)
	}

	// PAT 不能管理令牌。
	if w := e.doJSON(http.MethodGet, "/cli-tokens", pat, nil); w.Code != http.StatusForbidden {
		t.Fatalf("PAT list = %d, want 403", w.Code)
	}
	if w := e.doJSON(http.MethodPost, "/cli-tokens", pat, map[string]string{"name": "x"}); w.Code != http.StatusForbidden {
		t.Fatalf("PAT create = %d, want 403", w.Code)
	}
	if w := e.doJSON(http.MethodDelete, "/cli-tokens/"+encodeID(id), pat, nil); w.Code != http.StatusForbidden {
		t.Fatalf("PAT revoke = %d, want 403", w.Code)
	}

	// 他人的令牌 → 404。
	other, err := e.repo.Create("other", "secret123")
	if err != nil {
		t.Fatalf("create other: %v", err)
	}
	ot, err := e.repo.CreateCliToken(other.ID, "pc", strings.Repeat("d", 64), "fbt_dddddddd")
	if err != nil {
		t.Fatalf("other token: %v", err)
	}
	if w := e.doJSON(http.MethodDelete, "/cli-tokens/"+encodeID(ot.ID), e.jwt, nil); w.Code != http.StatusNotFound {
		t.Fatalf("revoke other's = %d, want 404", w.Code)
	}
	if w := e.doJSON(http.MethodDelete, "/cli-tokens/999999", e.jwt, nil); w.Code != http.StatusNotFound {
		t.Fatalf("revoke missing = %d, want 404", w.Code)
	}

	// 吊销本人的 → 204，审计记录，随后可重建同名。
	if w := e.doJSON(http.MethodDelete, "/cli-tokens/"+encodeID(id), e.jwt, nil); w.Code != http.StatusNoContent {
		t.Fatalf("revoke = %d, want 204", w.Code)
	}
	var audits int
	_ = e.repo.db.QueryRow(
		`SELECT COUNT(*) FROM blog_audit_logs WHERE action IN ('cli_token_create','cli_token_revoke') AND detail = 'mac'`,
	).Scan(&audits)
	if audits != 2 {
		t.Fatalf("audit rows = %d, want 2", audits)
	}
	e.createToken(t, "mac")
}

// TestCliWhoamiAndLogout JWT 调 /cli/* → 400；PAT whoami 返回身份；logout 后同 token 401。
func TestCliWhoamiAndLogout(t *testing.T) {
	e := newAPIEnv(t)
	created := e.createToken(t, "laptop")
	pat, _ := created["token"].(string)

	if w := e.doJSON(http.MethodGet, "/cli/whoami", e.jwt, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("JWT whoami = %d, want 400", w.Code)
	}
	if w := e.doJSON(http.MethodPost, "/cli/logout", e.jwt, nil); w.Code != http.StatusBadRequest {
		t.Fatalf("JWT logout = %d, want 400", w.Code)
	}

	w := e.doJSON(http.MethodGet, "/cli/whoami", pat, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PAT whoami = %d %s", w.Code, w.Body.String())
	}
	var me map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &me)
	if me["username"] != "blogtester" || me["tokenId"] != created["id"] || me["tokenName"] != "laptop" || me["isAdmin"] != true {
		t.Fatalf("whoami = %+v", me)
	}

	if w := e.doJSON(http.MethodPost, "/cli/logout", pat, nil); w.Code != http.StatusNoContent {
		t.Fatalf("logout = %d, want 204", w.Code)
	}
	if w := e.doJSON(http.MethodGet, "/cli/whoami", pat, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("whoami after logout = %d, want 401", w.Code)
	}
}

// TestCliTokenLastUsedThrottle 一分钟内多次请求只更新一次 last_used_*；超过一分钟再次更新。
func TestCliTokenLastUsedThrottle(t *testing.T) {
	e := newAPIEnv(t)
	created := e.createToken(t, "box")
	pat, _ := created["token"].(string)
	id := mustParseID(t, created["id"])

	read := func() (*time.Time, *string) {
		t.Helper()
		var at *time.Time
		var ip *string
		if err := e.repo.db.QueryRow(`SELECT last_used_at, last_used_ip FROM blog_cli_tokens WHERE id = $1`, id).Scan(&at, &ip); err != nil {
			t.Fatalf("read: %v", err)
		}
		return at, ip
	}

	e.doJSON(http.MethodGet, "/drafts", pat, nil)
	first, ip := read()
	if first == nil || ip == nil || *ip == "" {
		t.Fatalf("first use should record time and ip: %v %v", first, ip)
	}
	e.doJSON(http.MethodGet, "/drafts", pat, nil)
	e.doJSON(http.MethodGet, "/drafts", pat, nil)
	second, _ := read()
	if !second.Equal(*first) {
		t.Fatalf("一分钟内不应重复更新: %v → %v", first, second)
	}

	if _, err := e.repo.db.Exec(`UPDATE blog_cli_tokens SET last_used_at = NOW() - INTERVAL '2 minutes' WHERE id = $1`, id); err != nil {
		t.Fatalf("age: %v", err)
	}
	aged, _ := read()
	e.doJSON(http.MethodGet, "/drafts", pat, nil)
	third, _ := read()
	if !third.After(*aged) {
		t.Fatalf("超过一分钟应再次更新: %v → %v", aged, third)
	}
}

// gifBytes 是能被 http.DetectContentType 识别为 image/gif 的最小内容。
var gifBytes = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")

func (e *apiEnv) upload(t *testing.T, token, filename string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("form: %v", err)
	}
	_, _ = fw.Write(data)
	_ = mw.Close()
	return e.do(http.MethodPost, "/assets", token, &buf, mw.FormDataContentType())
}

// TestUploadDedupAndPublicMedia 上传返回 url；同用户同内容第二次 200 同一记录；
// /media/:sha256 匿名 200，MIME 与缓存头正确，GIF 为 image/gif；非法格式、不存在 → 404。
func TestUploadDedupAndPublicMedia(t *testing.T) {
	e := newAPIEnv(t)

	w := e.upload(t, e.jwt, "a.gif", gifBytes)
	if w.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", w.Code, w.Body.String())
	}
	var first map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &first)
	sum := sha256.Sum256(gifBytes)
	sha := hex.EncodeToString(sum[:])
	if first["url"] != "/api/v1/blog/media/"+sha || first["mime"] != "image/gif" {
		t.Fatalf("upload resp = %+v", first)
	}
	if _, ok := first["previewUrl"]; ok {
		t.Fatalf("previewUrl 应已移除: %+v", first)
	}
	if matches, _ := filepath.Glob(filepath.Join(e.dir, sha+".gif")); len(matches) != 1 {
		t.Fatalf("GIF 应落盘为 .gif")
	}

	// 去重：同用户同内容（经 PAT）→ 200 同一记录，不新建行。
	pat, _ := e.createToken(t, "up")["token"].(string)
	w = e.upload(t, pat, "b.gif", gifBytes)
	if w.Code != http.StatusOK {
		t.Fatalf("dedup upload = %d, want 200", w.Code)
	}
	var second map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	if second["id"] != first["id"] || second["filename"] != "a.gif" {
		t.Fatalf("dedup should return existing row: %+v vs %+v", second, first)
	}
	var n int
	_ = e.repo.db.QueryRow(`SELECT COUNT(*) FROM blog_assets WHERE sha256 = $1`, sha).Scan(&n)
	if n != 1 {
		t.Fatalf("asset rows = %d, want 1", n)
	}

	// 匿名读取。
	w = e.do(http.MethodGet, "/media/"+sha, "", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("media = %d, want 200", w.Code)
	}
	if got := w.Header().Get("Content-Type"); got != "image/gif" {
		t.Errorf("Content-Type = %q, want image/gif", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q", got)
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if !bytes.Equal(w.Body.Bytes(), gifBytes) {
		t.Errorf("body mismatch")
	}

	for _, bad := range []string{strings.ToUpper(sha), sha[:63], sha + "0", strings.Repeat("0", 64)} {
		if w := e.do(http.MethodGet, "/media/"+bad, "", nil, ""); w.Code != http.StatusNotFound {
			t.Errorf("media %q = %d, want 404", bad, w.Code)
		}
	}

	// 旧的鉴权读取路由已删除。
	if w := e.doJSON(http.MethodGet, "/assets/"+first["id"].(string), e.jwt, nil); w.Code != http.StatusNotFound {
		t.Errorf("GET /assets/:id = %d, want 404", w.Code)
	}
}
