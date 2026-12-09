package blog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

// ==================== visibility 解析 ====================

func TestParseVisibility(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantPub string // 期望 *Visibility 指向的值；"-" 表示期望 nil
	}{
		{"create public", `{"visibility":"public"}`, "public"},
		{"create private", `{"visibility":"private"}`, "private"},
		{"create omit", `{"slug":"x","title":"y"}`, "-"},
		{"create empty", `{"visibility":""}`, ""}, // 显式空串 → 非 nil 指针指向 ""
	}
	for _, tc := range cases {
		var req CreateDraftRequest
		if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
			t.Fatalf("%s: unmarshal: %v", tc.name, err)
		}
		switch tc.wantPub {
		case "-":
			if req.Visibility != nil {
				t.Errorf("%s: visibility = %v, want nil", tc.name, *req.Visibility)
			}
		default:
			if req.Visibility == nil || *req.Visibility != tc.wantPub {
				got := "<nil>"
				if req.Visibility != nil {
					got = *req.Visibility
				}
				t.Errorf("%s: visibility = %s, want %s", tc.name, got, tc.wantPub)
			}
		}
	}

	// PublishRequest 可缺省 visibility（保持原可见性）。
	var pr PublishRequest
	if err := json.Unmarshal([]byte(`{}`), &pr); err != nil {
		t.Fatalf("publish empty unmarshal: %v", err)
	}
	if pr.Visibility != nil {
		t.Errorf("empty publish visibility = %v, want nil", *pr.Visibility)
	}
	if err := json.Unmarshal([]byte(`{"visibility":"public"}`), &pr); err != nil {
		t.Fatalf("publish unmarshal: %v", err)
	}
	if pr.Visibility == nil || *pr.Visibility != "public" {
		t.Fatalf("publish visibility not parsed")
	}
}

// TestValidatePublishTimes 校验历史发布时间不能在未来，且不能与定时发布同时提交。
func TestValidatePublishTimes(t *testing.T) {
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	past := now.Add(-24 * time.Hour)
	future := now.Add(time.Hour)

	if err := validatePublishTimes(PublishRequest{PublishedAt: &past}, now); err != nil {
		t.Fatalf("历史发布时间应允许: %v", err)
	}
	if err := validatePublishTimes(PublishRequest{PublishedAt: &future}, now); err == nil {
		t.Fatal("未来 publishedAt 应拒绝")
	}
	if err := validatePublishTimes(PublishRequest{PublishedAt: &past, ScheduledPublishAt: &future}, now); err == nil {
		t.Fatal("publishedAt 与 scheduledPublishAt 同时提交应拒绝")
	}
	if err := validatePublishTimes(PublishRequest{SyncCreatedAt: true}, now); err == nil {
		t.Fatal("syncCreatedAt 未同时提交 publishedAt 应拒绝")
	}
}

// ==================== slug 校验 ====================

func TestValidSlug(t *testing.T) {
	cases := map[string]bool{
		"hello-world":     true,
		"hello":           true,
		"a-b-1-2":         true,
		"欢迎来到fluxblog":    true, // 中文 slug 允许
		"markdown-能力演示":   true,
		"":                false,
		"Hello":           false, // 大写仍拒绝
		"-leading":        false,
		"trailing-":       false,
		"with_underscore": false,
		"with.dot":        false,
		"hello world":     false,
	}
	for slug, want := range cases {
		if got := ValidSlug(slug); got != want {
			t.Errorf("ValidSlug(%q) = %v, want %v", slug, got, want)
		}
	}
}

// ==================== JWT 隔离与刷新 ====================

const testSecret = "test-blog-secret-must-be-at-least-32-chars-long"

func TestJWTRoundTrip(t *testing.T) {
	u := &BlogUser{ID: 7, Username: "alice", TokenVersion: 3, IsEnabled: true}
	token, exp, err := GenerateToken(u, testSecret)
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if token == "" || exp == 0 {
		t.Fatal("empty token/exp")
	}
	claims, err := ParseToken(token, testSecret)
	if err != nil {
		t.Fatalf("ParseToken: %v", err)
	}
	if claims.UserID != 7 || claims.Username != "alice" || claims.TokenVersion != 3 {
		t.Errorf("claims mismatch: %+v", claims)
	}
	if claims.Issuer != blogIssuer || claims.Audience[0] != blogAudience {
		t.Errorf("iss/aud mismatch: %s / %v", claims.Issuer, claims.Audience)
	}
}

// 跨域拒绝：用另一个 secret 签发的 token 不能通过 blog 校验。
func TestJWTCrossDomainRejected(t *testing.T) {
	u := &BlogUser{ID: 1, Username: "x", TokenVersion: 0}
	otherSecret := "another-blog-secret-must-be-at-least-32-chars-long!!"
	token, _, _ := GenerateToken(u, otherSecret)
	if _, err := ParseToken(token, testSecret); err == nil {
		t.Fatal("token signed with different secret should be rejected")
	}
}

// iss/aud 校验：篡改 issuer 的 token 应被拒绝。
func TestJWTIssuerAudienceEnforced(t *testing.T) {
	// 手动构造一个 iss 不匹配的 token
	claims := Claims{
		UserID: 1, Username: "x", TokenVersion: 0,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: "evil", Audience: jwt.ClaimStrings{blogAudience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, _ := tok.SignedString([]byte(testSecret))
	if _, err := ParseToken(s, testSecret); err == nil {
		t.Fatal("token with wrong issuer should be rejected")
	}
}

// 刷新：签发于 29 天前的过期 token 仍可续期。
func TestParseTokenForRefreshAllowsExpired(t *testing.T) {
	issuedAt := time.Now().Add(-29 * 24 * time.Hour)
	claims := Claims{
		UserID: 5, Username: "bob", TokenVersion: 1,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    blogIssuer,
			Audience:  jwt.ClaimStrings{blogAudience},
			ExpiresAt: jwt.NewNumericDate(issuedAt.Add(AccessTokenTTL)),
			IssuedAt:  jwt.NewNumericDate(issuedAt),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, _ := tok.SignedString([]byte(testSecret))
	c, err := ParseTokenForRefresh(s, testSecret)
	if err != nil {
		t.Fatalf("expired-but-recent token should refresh: %v", err)
	}
	if c.UserID != 5 {
		t.Errorf("claims mismatch: %+v", c)
	}
}

// 超过刷新宽限窗口的 token 应被拒绝。
func TestParseTokenForRefreshWindowExpired(t *testing.T) {
	issuedAt := time.Now().Add(-31 * 24 * time.Hour)
	claims := Claims{
		UserID: 5, Username: "bob", TokenVersion: 1,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    blogIssuer,
			Audience:  jwt.ClaimStrings{blogAudience},
			ExpiresAt: jwt.NewNumericDate(issuedAt.Add(AccessTokenTTL)),
			IssuedAt:  jwt.NewNumericDate(issuedAt),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, _ := tok.SignedString([]byte(testSecret))
	if _, err := ParseTokenForRefresh(s, testSecret); err == nil {
		t.Fatal("token older than refresh window should be rejected")
	}
}

// ==================== 日报 / 周报日期与权限 ====================

func TestNormalizeReportDateAndWeekBounds(t *testing.T) {
	if d, err := NormalizeReportDate(KindPost, nil); err != nil || d != nil {
		t.Fatalf("post nil reportDate = (%v, %v), want (nil, nil)", d, err)
	}
	if _, err := NormalizeReportDate(KindPost, strPtr("2026-12-07")); err == nil {
		t.Fatal("post with non-empty reportDate should fail")
	}
	if _, err := NormalizeReportDate(KindDaily, nil); err == nil {
		t.Fatal("daily without reportDate should fail")
	}
	gotDaily, err := NormalizeReportDate(KindDaily, strPtr("2026-12-09"))
	if err != nil || gotDaily == nil || *gotDaily != "2026-12-09" {
		t.Fatalf("daily normalize = (%v, %v), want 2026-12-09", gotDaily, err)
	}
	// 2026-12-09 是周三，周报应规范化到周一 2026-12-07
	gotWeekly, err := NormalizeReportDate(KindWeekly, strPtr("2026-12-09"))
	if err != nil || gotWeekly == nil || *gotWeekly != "2026-12-07" {
		t.Fatalf("weekly from Wed = (%v, %v), want 2026-12-07", gotWeekly, err)
	}
	// ISO 周 2026-W50 周一也是 2026-12-07，周日 2026-12-13
	ws, we, err := WeekBounds("2026-W50")
	if err != nil || ws != "2026-12-07" || we != "2026-12-13" {
		t.Fatalf("WeekBounds(2026-W50) = (%s, %s, %v), want (2026-12-07, 2026-12-13, nil)", ws, we, err)
	}
	if _, _, err := WeekBounds("2026-W99"); err == nil {
		t.Fatal("invalid ISO week should fail")
	}
}

func TestAdminOnlyGuardBlocksNormalBlogUsers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewHandler(nil, testSecret, "", fakeAdminVerifier{"boss": true})

	run := func(username string) int {
		w := httptest.NewRecorder()
		r := gin.New()
		r.GET("/reports", func(c *gin.Context) {
			if username != "" {
				c.Set("blogUsername", username)
			}
			c.Next()
		}, h.adminOnlyGuard(), func(c *gin.Context) {
			c.Status(http.StatusOK)
		})
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/reports", nil))
		return w.Code
	}

	if code := run(""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", code)
	}
	if code := run("regular-reader"); code != http.StatusForbidden {
		t.Fatalf("regular user status = %d, want 403", code)
	}
	if code := run("boss"); code != http.StatusOK {
		t.Fatalf("admin user status = %d, want 200", code)
	}
}

func TestBuildUpdateDraftSetsNoDuplicateColumns(t *testing.T) {
	projID := int64(42)
	sets, args, err := buildUpdateDraftSets(KindDaily, strPtr("2026-12-07"), UpdateDraftRequest{
		Kind:        strPtr(KindDaily),
		ReportDate:  strPtr("2026-12-07"),
		Visibility:  strPtr(VisibilityPrivate),
		ProjectID:   &projID,
		Markdown:    strPtr("updated"),
		BaseVersion: 1,
	})
	if err != nil {
		t.Fatalf("buildUpdateDraftSets: %v", err)
	}
	seen := map[string]int{}
	for _, s := range sets {
		col := strings.TrimSpace(strings.SplitN(s, "=", 2)[0])
		seen[col]++
		if seen[col] > 1 {
			t.Fatalf("duplicate column assignment for %q in %v", col, sets)
		}
	}
	if seen["visibility"] != 1 || seen["project_id"] != 1 {
		t.Fatalf("expected visibility and project_id set once, got %v", seen)
	}
	if len(args) != 3 { // kind, report_date, markdown
		t.Fatalf("unexpected args count = %d (%v)", len(args), args)
	}

	if _, _, err := buildUpdateDraftSets(KindDaily, strPtr("2026-12-07"), UpdateDraftRequest{
		Visibility:  strPtr(VisibilityPublic),
		BaseVersion: 1,
	}); err != ErrReportVisibility {
		t.Fatalf("report public visibility err = %v, want ErrReportVisibility", err)
	}
}
