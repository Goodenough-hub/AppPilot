package blog

import (
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"apppilot-server/internal/db"
	_ "github.com/lib/pq"
)

// testDSN 返回测试用 PG 连接串（来自 APPLOT_TEST_DSN）。未设置则跳过集成测试。
func testDSN(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("APPPLOT_TEST_DSN")
	if dsn == "" {
		t.Skip("APPPLOT_TEST_DSN not set; skipping PG integration tests")
	}
	pg, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	if err := pg.Ping(); err != nil {
		t.Fatalf("ping pg: %v", err)
	}
	// 确保 schema 最新（含增量表/列），与 serve 启动行为一致。
	if err := db.MigrateBlog(pg); err != nil {
		t.Fatalf("migrate blog: %v", err)
	}
	return pg
}

// truncateBlog 清空 blog 表族，保证用例隔离。
func truncateBlog(t *testing.T, pg *sql.DB) {
	t.Helper()
	for _, tbl := range []string{
		"blog_audit_logs", "blog_draft_versions", "blog_cli_tokens",
		"blog_assets", "blog_drafts", "blog_tags", "blog_projects", "blog_users",
	} {
		if _, err := pg.Exec("TRUNCATE TABLE " + tbl + " RESTART IDENTITY CASCADE"); err != nil {
			t.Fatalf("truncate %s: %v", tbl, err)
		}
	}
}

func newBlogUser(t *testing.T, pg *sql.DB) (int64, *Repository) {
	t.Helper()
	repo := NewRepository(pg)
	u, err := repo.Create("blogtester", "secret123")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u.ID, repo
}

// TestMigrationIdempotent MigrateBlog 连续执行两次不报错（幂等 + 增量列/索引）。
func TestMigrationIdempotent(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	if err := db.MigrateBlog(pg); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	if err := db.MigrateBlog(pg); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
}

// TestDraftVersionAndCheckpoint 草稿版本递增 + 检查点策略（5min 内不自动写、手动写）。
func TestDraftVersionAndCheckpoint(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	d, err := repo.CreateDraft(uid, Draft{Slug: "p1", Title: "T", Markdown: "v0"})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	if d.Version != 1 {
		t.Fatalf("version = %d, want 1", d.Version)
	}
	// v1 检查点应在创建时写入
	vs, _ := repo.ListVersions(d.ID)
	if len(vs) != 1 || vs[0].Version != 1 {
		t.Fatalf("expected 1 checkpoint at v1, got %d", len(vs))
	}

	// 保存（baseVersion=1）→ version 2；5min 内不应自动新增检查点
	d2, _, err := repo.UpdateDraft(uid, d.ID, 1, UpdateDraftRequest{Markdown: strPtr("v1")})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if d2.Version != 2 {
		t.Fatalf("version = %d, want 2", d2.Version)
	}
	vs, _ = repo.ListVersions(d.ID)
	if len(vs) != 1 {
		t.Fatalf("5min 内不应自动新增检查点，got %d", len(vs))
	}

	// 手动检查点 → v2
	if err := repo.CreateCheckpoint(d2); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	vs, _ = repo.ListVersions(d.ID)
	if len(vs) != 2 || vs[0].Version != 2 {
		t.Fatalf("expected v2 checkpoint, got %+v", vs)
	}
}

// TestUpdateDraftConflict 过期 baseVersion 返回 409 + 服务端版本。
func TestUpdateDraftConflict(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	d, _ := repo.CreateDraft(uid, Draft{Slug: "c", Title: "T", Markdown: "a"})
	_, _, _ = repo.UpdateDraft(uid, d.ID, 1, UpdateDraftRequest{Markdown: strPtr("b")}) // version 2
	// 用过期 baseVersion=1 再保存 → 冲突
	_, serverVersion, err := repo.UpdateDraft(uid, d.ID, 1, UpdateDraftRequest{Markdown: strPtr("c")})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict, got %v", err)
	}
	if serverVersion != 2 {
		t.Fatalf("serverVersion = %d, want 2", serverVersion)
	}
}

// TestRestoreVersion 恢复版本写入新版本快照。
func TestRestoreVersion(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	d, _ := repo.CreateDraft(uid, Draft{Slug: "r", Title: "T", Markdown: "a"})
	_, _, _ = repo.UpdateDraft(uid, d.ID, 1, UpdateDraftRequest{Markdown: strPtr("b")}) // v2 + manual? no
	repo.CreateCheckpoint(&Draft{ID: d.ID, UserID: uid, Version: 2, Title: "T", Markdown: "b"})
	restored, err := repo.RestoreVersion(uid, d.ID, 2)
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if restored.Version != 3 {
		t.Fatalf("restored version = %d, want 3", restored.Version)
	}
	if restored.Markdown != "b" {
		t.Fatalf("restored markdown = %s, want b", restored.Markdown)
	}
}

// 为测试引入的引用，避免 import 抖动。
var _ = time.Second

func ptrString(s string) *string { return &s }

// publishForTest 把草稿直接置为已发布（保留其现有 visibility），供读接口测试。
func publishForTest(t *testing.T, repo *Repository, id int64) {
	t.Helper()
	d, err := repo.GetDraftByID(id)
	if err != nil {
		t.Fatalf("get draft: %v", err)
	}
	if _, err := repo.PublishDraft(id, PublishRequest{Visibility: &d.Visibility}); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// TestPublishSyncFlip 发布/撤回为 DB 内同步翻转：published_version/published_at 写入，
// 撤回回 draft，再发布保留 visibility，且发布状态变化不影响草稿修改时间。
func TestPublishSyncFlip(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	d, _ := repo.CreateDraft(uid, Draft{Slug: "flip", Title: "T", Markdown: "m", Visibility: VisibilityPublic})
	modifiedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := pg.Exec(`UPDATE blog_drafts SET updated_at = $1 WHERE id = $2`, modifiedAt, d.ID); err != nil {
		t.Fatalf("set modified time: %v", err)
	}

	pub, err := repo.PublishDraft(d.ID, PublishRequest{Visibility: ptrString(VisibilityPublic)})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if pub.Status != StatusPublished {
		t.Fatalf("status = %s, want published", pub.Status)
	}
	if pub.PublishedVersion == nil || *pub.PublishedVersion != d.Version {
		t.Fatalf("published_version = %v, want %d", pub.PublishedVersion, d.Version)
	}
	if pub.PublishedAt == nil {
		t.Fatal("published_at should be set on first publish")
	}
	if !pub.UpdatedAt.UTC().Equal(modifiedAt) {
		t.Fatalf("updated_at = %v, want %v after publish", pub.UpdatedAt, modifiedAt)
	}
	firstAt := *pub.PublishedAt

	// 撤回 → draft，visibility 保留。
	unpub, err := repo.UnpublishDraft(d.ID)
	if err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	if unpub.Status != StatusDraft {
		t.Fatalf("status = %s, want draft", unpub.Status)
	}
	if unpub.Visibility != VisibilityPublic {
		t.Fatalf("visibility = %s, want public (preserved)", unpub.Visibility)
	}
	if !unpub.UpdatedAt.UTC().Equal(modifiedAt) {
		t.Fatalf("updated_at = %v, want %v after unpublish", unpub.UpdatedAt, modifiedAt)
	}

	// 再发布：published_at 保持首次值不变。
	pub2, _ := repo.PublishDraft(d.ID, PublishRequest{Visibility: ptrString(VisibilityPrivate)})
	if pub2.Visibility != VisibilityPrivate {
		t.Fatalf("re-publish visibility = %s, want private", pub2.Visibility)
	}
	if pub2.PublishedAt == nil || !pub2.PublishedAt.UTC().Equal(firstAt.UTC()) {
		t.Fatalf("published_at = %v, want %v (preserved)", pub2.PublishedAt, firstAt)
	}
	if !pub2.UpdatedAt.UTC().Equal(modifiedAt) {
		t.Fatalf("updated_at = %v, want %v after re-publish", pub2.UpdatedAt, modifiedAt)
	}
}

// TestPublishWithHistoricalTime 首次立即发布可指定历史时间，重新发布不传时保持原值，显式传入时覆盖。
func TestPublishWithHistoricalTime(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	d, _ := repo.CreateDraft(uid, Draft{Slug: "historical", Title: "T"})
	firstAt := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Microsecond)

	pub, err := repo.PublishDraft(d.ID, PublishRequest{PublishedAt: &firstAt, SyncCreatedAt: true})
	if err != nil || pub.PublishedAt == nil || !pub.PublishedAt.UTC().Equal(firstAt) {
		t.Fatalf("first publish published_at = %v err=%v, want %v", pub.PublishedAt, err, firstAt)
	}
	if !pub.CreatedAt.UTC().Equal(firstAt) {
		t.Fatalf("first publish created_at = %v, want %v", pub.CreatedAt, firstAt)
	}
	if _, err := repo.UnpublishDraft(d.ID); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	preserved, err := repo.PublishDraft(d.ID, PublishRequest{})
	if err != nil || preserved.PublishedAt == nil || !preserved.PublishedAt.UTC().Equal(firstAt) {
		t.Fatalf("re-publish published_at = %v err=%v, want preserved %v", preserved.PublishedAt, err, firstAt)
	}

	overriddenAt := firstAt.Add(24 * time.Hour)
	overridden, err := repo.PublishDraft(d.ID, PublishRequest{PublishedAt: &overriddenAt})
	if err != nil || overridden.PublishedAt == nil || !overridden.PublishedAt.UTC().Equal(overriddenAt) {
		t.Fatalf("override published_at = %v err=%v, want %v", overridden.PublishedAt, err, overriddenAt)
	}
}

// TestUpdatePublishedAt 已发布与已撤回文章均可修改；未发布拒绝、非属主不可见，且其他字段不变。
func TestUpdatePublishedAt(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)
	d, _ := repo.CreateDraft(uid, Draft{Slug: "change-time", Title: "T", Visibility: VisibilityPublic})
	pub, err := repo.PublishDraft(d.ID, PublishRequest{})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	scheduledAt := time.Now().Add(24 * time.Hour).UTC().Truncate(time.Microsecond)
	modifiedAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := pg.Exec(
		`UPDATE blog_drafts SET scheduled_publish_at = $1, updated_at = $2 WHERE id = $3`,
		scheduledAt, modifiedAt, d.ID,
	); err != nil {
		t.Fatalf("set unchanged fields: %v", err)
	}

	newAt := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Microsecond)
	updated, oldAt, err := repo.UpdatePublishedAt(uid, d.ID, newAt, true)
	if err != nil {
		t.Fatalf("update published_at: %v", err)
	}
	if pub.PublishedAt == nil || !oldAt.UTC().Equal(pub.PublishedAt.UTC()) {
		t.Fatalf("old published_at = %v, want %v", oldAt, pub.PublishedAt)
	}
	if updated.PublishedAt == nil || !updated.PublishedAt.UTC().Equal(newAt) {
		t.Fatalf("published_at = %v, want %v", updated.PublishedAt, newAt)
	}
	if !updated.CreatedAt.UTC().Equal(newAt) {
		t.Fatalf("created_at = %v, want %v", updated.CreatedAt, newAt)
	}
	if updated.Status != pub.Status || updated.Version != pub.Version ||
		updated.PublishedVersion == nil || pub.PublishedVersion == nil || *updated.PublishedVersion != *pub.PublishedVersion {
		t.Fatalf("publish state changed: before=%+v after=%+v", pub, updated)
	}
	if updated.ScheduledPublishAt == nil || !updated.ScheduledPublishAt.UTC().Equal(scheduledAt) {
		t.Fatalf("scheduled_publish_at = %v, want %v", updated.ScheduledPublishAt, scheduledAt)
	}
	if !updated.UpdatedAt.UTC().Equal(modifiedAt) {
		t.Fatalf("updated_at = %v, want %v", updated.UpdatedAt, modifiedAt)
	}

	if _, err := repo.UnpublishDraft(d.ID); err != nil {
		t.Fatalf("unpublish: %v", err)
	}
	withdrawnAt := newAt.Add(-24 * time.Hour)
	withdrawn, _, err := repo.UpdatePublishedAt(uid, d.ID, withdrawnAt, false)
	if err != nil || withdrawn.Status != StatusDraft || withdrawn.PublishedAt == nil || !withdrawn.PublishedAt.UTC().Equal(withdrawnAt) {
		t.Fatalf("update withdrawn draft: draft=%+v err=%v", withdrawn, err)
	}
	if !withdrawn.CreatedAt.UTC().Equal(newAt) {
		t.Fatalf("syncCreatedAt=false changed created_at: %v, want %v", withdrawn.CreatedAt, newAt)
	}

	never, _ := repo.CreateDraft(uid, Draft{Slug: "never-published", Title: "T"})
	if _, _, err := repo.UpdatePublishedAt(uid, never.ID, newAt, false); !errors.Is(err, ErrDraftNeverPublished) {
		t.Fatalf("never-published err=%v, want ErrDraftNeverPublished", err)
	}
	otherUser, err := repo.Create("published-at-other", "secret123")
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	if _, _, err := repo.UpdatePublishedAt(otherUser.ID, d.ID, newAt, false); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("other owner err=%v, want ErrDraftNotFound", err)
	}
}

// TestPublishedListsOrderByFirstPublishTime 更新旧文章后，公开与搜索列表仍按首次发布时间排序。
func TestPublishedListsOrderByFirstPublishTime(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	older, _ := repo.CreateDraft(uid, Draft{Slug: "older", Title: "Older", Markdown: "searchable", Visibility: VisibilityPublic})
	newer, _ := repo.CreateDraft(uid, Draft{Slug: "newer", Title: "Newer", Markdown: "searchable", Visibility: VisibilityPublic})
	publishForTest(t, repo, older.ID)
	publishForTest(t, repo, newer.ID)

	oldPublishedAt := time.Now().Add(-48 * time.Hour)
	newPublishedAt := time.Now().Add(-24 * time.Hour)
	if _, err := pg.Exec(
		`UPDATE blog_drafts
		 SET published_at = CASE id WHEN $1 THEN $2::timestamptz WHEN $3 THEN $4::timestamptz END,
		     updated_at = CASE id WHEN $1 THEN NOW() WHEN $3 THEN $4::timestamptz END
		 WHERE id IN ($1, $3)`,
		older.ID, oldPublishedAt, newer.ID, newPublishedAt,
	); err != nil {
		t.Fatalf("set article times: %v", err)
	}

	posts, err := repo.ListPublishedPublic(nil)
	if err != nil {
		t.Fatalf("list public posts: %v", err)
	}
	if len(posts) != 2 || posts[0].Slug != "newer" || posts[1].Slug != "older" {
		t.Fatalf("public order = %+v, want newer then older", posts)
	}

	results, _, err := repo.SearchPublic("searchable", nil, 10, 0)
	if err != nil {
		t.Fatalf("search public posts: %v", err)
	}
	if len(results) != 2 || results[0].Slug != "newer" || results[1].Slug != "older" {
		t.Fatalf("search order = %+v, want newer then older", results)
	}
}

// TestVisibilityFilter 公开/私有可见性过滤：ListPublishedPublic 只回 public+published，
// ListPublishedPrivate 只回 private+published。
func TestVisibilityFilter(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	pub, _ := repo.CreateDraft(uid, Draft{Slug: "pub", Title: "公开", Markdown: "m", Visibility: VisibilityPublic})
	priv, _ := repo.CreateDraft(uid, Draft{Slug: "priv", Title: "私有", Markdown: "m"}) // 默认 private
	publishForTest(t, repo, pub.ID)
	publishForTest(t, repo, priv.ID)

	got, err := repo.ListPublishedPublic(nil)
	if err != nil {
		t.Fatalf("list public: %v", err)
	}
	if len(got) != 1 || got[0].Slug != "pub" {
		t.Fatalf("ListPublishedPublic = %+v, want only pub", got)
	}
	privs, err := repo.ListPublishedPrivate(uid)
	if err != nil {
		t.Fatalf("list private: %v", err)
	}
	if len(privs) != 1 || privs[0].Slug != "priv" {
		t.Fatalf("ListPublishedPrivate = %+v, want only priv", privs)
	}
}

// TestPublicPrivateRead 单篇按 slug 读取的可见性隔离。
func TestPublicPrivateRead(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	pub, _ := repo.CreateDraft(uid, Draft{Slug: "pub", Title: "T", Markdown: "正文", Visibility: VisibilityPublic})
	priv, _ := repo.CreateDraft(uid, Draft{Slug: "priv", Title: "T", Markdown: "私密正文"})
	publishForTest(t, repo, pub.ID)
	publishForTest(t, repo, priv.ID)

	// 公开 slug 匿名可读；私有 slug 公开接口 404。
	if d, err := repo.GetPublishedPublicBySlug("pub"); err != nil || d.Markdown != "正文" {
		t.Fatalf("public read pub: err=%v d=%+v", err, d)
	}
	if _, err := repo.GetPublishedPublicBySlug("priv"); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("public read priv: err=%v, want ErrDraftNotFound", err)
	}
	// 私有 slug 属主可读；公开 slug 私有接口 404。
	if d, err := repo.GetPublishedPrivateBySlug(uid, "priv"); err != nil || d.Markdown != "私密正文" {
		t.Fatalf("private read priv: err=%v d=%+v", err, d)
	}
	if _, err := repo.GetPublishedPrivateBySlug(uid, "pub"); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("private read pub: err=%v, want ErrDraftNotFound", err)
	}
}

// TestDraftIsPublicPublished 公开图片免鉴权判定的依据：仅 public+published 为 true。
func TestDraftIsPublicPublished(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	pub, _ := repo.CreateDraft(uid, Draft{Slug: "pub", Title: "T", Markdown: "m", Visibility: VisibilityPublic})
	priv, _ := repo.CreateDraft(uid, Draft{Slug: "priv", Title: "T", Markdown: "m"})

	// 未发布 → false
	if ok, _ := repo.DraftIsPublicPublished(pub.ID); ok {
		t.Fatalf("draft (not published) should not be public-published")
	}
	publishForTest(t, repo, pub.ID)
	publishForTest(t, repo, priv.ID)
	if ok, _ := repo.DraftIsPublicPublished(pub.ID); !ok {
		t.Fatalf("public+published should be true")
	}
	if ok, _ := repo.DraftIsPublicPublished(priv.ID); ok {
		t.Fatalf("private+published should be false")
	}
}

// TestImportDraftIdempotent 重复导入同 slug 不产生新行，字段被更新，published_at 保留首次值。
func TestImportDraftIdempotent(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	firstAt := time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC)
	d1 := Draft{Slug: "imp", Title: "v1", Description: "d", Markdown: "a", Version: 1}
	if _, err := repo.ImportDraft(uid, d1, &firstAt, true); err != nil {
		t.Fatalf("import 1: %v", err)
	}
	d2 := Draft{Slug: "imp", Title: "v2", Description: "d2", Markdown: "b", Version: 1}
	if _, err := repo.ImportDraft(uid, d2, &firstAt, true); err != nil {
		t.Fatalf("import 2: %v", err)
	}

	// 仅一行
	var n int
	if err := pg.QueryRow(`SELECT COUNT(*) FROM blog_drafts WHERE slug = 'imp'`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("rows = %d, want 1 (idempotent)", n)
	}
	got, err := repo.GetPublishedPublicBySlug("imp")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Title != "v2" || got.Markdown != "b" {
		t.Fatalf("updated fields wrong: title=%s markdown=%s", got.Title, got.Markdown)
	}
	if got.Status != StatusPublished || got.Visibility != VisibilityPublic {
		t.Fatalf("status=%s visibility=%s, want published/public", got.Status, got.Visibility)
	}
	if got.PublishedAt == nil || !got.PublishedAt.UTC().Equal(firstAt) {
		t.Fatalf("published_at = %v, want %v (preserved)", got.PublishedAt, firstAt)
	}
	if got.Version != 2 {
		t.Fatalf("version = %d, want 2 (re-import bumps version)", got.Version)
	}
	if got.PublishedVersion == nil || *got.PublishedVersion != 2 {
		t.Fatalf("published_version = %v, want 2", got.PublishedVersion)
	}
}

// TestSearchPublic ILIKE 命中公开已发布，私有不命中。
func TestSearchPublic(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	pub, _ := repo.CreateDraft(uid, Draft{Slug: "s-pub", Title: "搜索关键词", Markdown: "正文含关键词", Visibility: VisibilityPublic})
	priv, _ := repo.CreateDraft(uid, Draft{Slug: "s-priv", Title: "搜索关键词私密", Markdown: "x"})
	publishForTest(t, repo, pub.ID)
	publishForTest(t, repo, priv.ID)

	items, total, err := repo.SearchPublic("关键词", nil, 10, 0)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].Slug != "s-pub" {
		t.Fatalf("search = total=%d items=%+v, want only s-pub", total, items)
	}
}

// TestSearchPublicUsesPublishedSnapshot 发布后编辑草稿，搜索只匹配已发布快照正文。
func TestSearchPublicUsesPublishedSnapshot(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	d, err := repo.CreateDraft(uid, Draft{
		Slug: "search-snapshot", Title: "Snapshot Search", Description: "desc",
		Markdown: "published-term", Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	publishForTest(t, repo, d.ID)
	if _, _, err := repo.UpdateDraft(uid, d.ID, d.Version, UpdateDraftRequest{Markdown: strPtr("draft-only-term")}); err != nil {
		t.Fatalf("update draft: %v", err)
	}

	items, total, err := repo.SearchPublic("draft-only-term", nil, 10, 0)
	if err != nil {
		t.Fatalf("search draft term: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("search draft-only term = total=%d items=%+v, want no hits", total, items)
	}

	items, total, err = repo.SearchPublic("published-term", nil, 10, 0)
	if err != nil {
		t.Fatalf("search published term: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].Slug != "search-snapshot" {
		t.Fatalf("search published term = total=%d items=%+v, want search-snapshot", total, items)
	}
}

// TestTrimVersionsKeepsPublishedSnapshot 快照裁剪保留最新 10 条及当前发布版本。
func TestTrimVersionsKeepsPublishedSnapshot(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	d, err := repo.CreateDraft(uid, Draft{
		Slug: "trim-snapshot", Title: "Trim Snapshot", Markdown: "published v1",
		Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	publishForTest(t, repo, d.ID)

	for i := range 11 {
		d, _, err = repo.UpdateDraft(uid, d.ID, d.Version, UpdateDraftRequest{Markdown: strPtr("draft edit")})
		if err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
		if err := repo.CreateCheckpoint(d); err != nil {
			t.Fatalf("checkpoint %d: %v", i, err)
		}
	}

	if _, err := repo.GetVersion(d.ID, 1); err != nil {
		t.Fatalf("published snapshot v1 was trimmed: %v", err)
	}
	if _, err := repo.GetVersion(d.ID, 2); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("old snapshot v2 should be trimmed, got err=%v", err)
	}
	got, err := repo.GetPublishedPublicBySlug("trim-snapshot")
	if err != nil {
		t.Fatalf("read published: %v", err)
	}
	if got.Markdown != "published v1" {
		t.Fatalf("published markdown = %q, want %q", got.Markdown, "published v1")
	}
}

// TestCreateCheckpointNilTags nil tags 也应以空数组写入快照，而不是 SQL NULL。
func TestCreateCheckpointNilTags(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	d, err := repo.CreateDraft(uid, Draft{Slug: "nil-tags", Title: "Nil Tags", Markdown: "a"})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	d2, _, err := repo.UpdateDraft(uid, d.ID, d.Version, UpdateDraftRequest{Markdown: strPtr("b")})
	if err != nil {
		t.Fatalf("update draft: %v", err)
	}
	if err := repo.CreateCheckpoint(&Draft{
		ID: d2.ID, UserID: uid, Version: d2.Version, Title: "Nil Tags", Markdown: "b", Tags: nil,
	}); err != nil {
		t.Fatalf("checkpoint with nil tags: %v", err)
	}
	v, err := repo.GetVersion(d.ID, d2.Version)
	if err != nil {
		t.Fatalf("get checkpoint: %v", err)
	}
	if len(v.Tags) != 0 || v.Markdown != "b" {
		t.Fatalf("checkpoint = tags=%v markdown=%q, want empty tags and markdown b", v.Tags, v.Markdown)
	}
}

// TestRenameTag 同步更新草稿与已发布快照，并禁止改成已存在的标签。
func TestRenameTag(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	d, err := repo.CreateDraft(uid, Draft{
		Slug: "tag-rename", Title: "Tag Rename", Tags: []string{"旧标签"}, Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	publishForTest(t, repo, d.ID)
	if _, err := repo.CreateDraft(uid, Draft{
		Slug: "existing-tag", Title: "Existing", Tags: []string{"已有标签"},
	}); err != nil {
		t.Fatalf("create conflict draft: %v", err)
	}
	otherUser, err := repo.Create("other-blog-user", "secret123")
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	otherDraft, err := repo.CreateDraft(otherUser.ID, Draft{
		Slug: "other-tag", Title: "Other", Tags: []string{"旧标签"},
	})
	if err != nil {
		t.Fatalf("create other draft: %v", err)
	}

	updated, err := repo.RenameTag(uid, "旧标签", "新标签")
	if err != nil || updated != 1 {
		t.Fatalf("rename tag: updated=%d err=%v", updated, err)
	}
	current, err := repo.GetDraft(uid, d.ID)
	if err != nil || len(current.Tags) != 1 || current.Tags[0] != "新标签" {
		t.Fatalf("current tags = %v err=%v, want [新标签]", current.Tags, err)
	}
	published, err := repo.GetPublishedPublicBySlug(d.Slug)
	if err != nil || len(published.Tags) != 1 || published.Tags[0] != "新标签" {
		t.Fatalf("published tags = %v err=%v, want [新标签]", published.Tags, err)
	}

	if _, err := repo.RenameTag(uid, "新标签", "已有标签"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rename to existing tag: err=%v want ErrConflict", err)
	}
	if _, err := repo.RenameTag(uid, "不存在", "另一个标签"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("rename missing tag: err=%v want ErrTagNotFound", err)
	}
	afterConflict, _ := repo.GetDraft(uid, d.ID)
	if len(afterConflict.Tags) != 1 || afterConflict.Tags[0] != "新标签" {
		t.Fatalf("tags changed after conflict: %v", afterConflict.Tags)
	}

	otherCurrent, _ := repo.GetDraft(otherUser.ID, otherDraft.ID)
	if len(otherCurrent.Tags) != 1 || otherCurrent.Tags[0] != "旧标签" {
		t.Fatalf("other user tags = %v, want [旧标签]", otherCurrent.Tags)
	}
}

// TestTagLifecycle 独立标签的新增、列表持久化、删除彻底清理草稿与已发布版本。
func TestTagLifecycle(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	// 创建独立标签（未关联任何文章），刷新后仍应存在。
	if _, err := repo.CreateTag(uid, "独立标签"); err != nil {
		t.Fatalf("create tag: %v", err)
	}
	if _, err := repo.CreateTag(uid, "独立标签"); !errors.Is(err, ErrConflict) {
		t.Fatalf("create dup tag: err=%v want ErrConflict", err)
	}
	if _, err := repo.CreateTag(uid, "  "); err == nil {
		t.Fatalf("create empty tag should fail")
	}

	tags, err := repo.ListTags(uid)
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	if len(tags) != 1 || tags[0] != "独立标签" {
		t.Fatalf("list tags = %v, want [独立标签]", tags)
	}

	// 草稿标签在保存时自动登记到 blog_tags。
	d, err := repo.CreateDraft(uid, Draft{
		Slug: "tag-life", Title: "T", Tags: []string{"文章标签"}, Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	publishForTest(t, repo, d.ID)

	tags, err = repo.ListTags(uid)
	if err != nil {
		t.Fatalf("list tags after draft: %v", err)
	}
	// 期望同时含独立标签与文章标签
	want := map[string]bool{"独立标签": true, "文章标签": true}
	for _, tg := range tags {
		delete(want, tg)
	}
	if len(want) > 0 {
		t.Fatalf("list tags = %v, missing %v", tags, want)
	}

	// 删除标签：草稿与已发布快照应同步移除。
	updated, err := repo.DeleteTag(uid, "文章标签")
	if err != nil || updated != 1 {
		t.Fatalf("delete tag: updated=%d err=%v", updated, err)
	}
	current, _ := repo.GetDraft(uid, d.ID)
	if len(current.Tags) != 0 {
		t.Fatalf("current tags after delete = %v, want []", current.Tags)
	}
	published, _ := repo.GetPublishedPublicBySlug(d.Slug)
	if len(published.Tags) != 0 {
		t.Fatalf("published tags after delete = %v, want []", published.Tags)
	}

	// 删除不存在的标签报 ErrTagNotFound。
	if _, err := repo.DeleteTag(uid, "不存在"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("delete missing tag: err=%v want ErrTagNotFound", err)
	}

	// 用户隔离：另一用户的标签互不影响。
	other, _ := repo.Create("other-tag-user", "secret123")
	if _, err := repo.CreateTag(other.ID, "他人标签"); err != nil {
		t.Fatalf("other user create tag: %v", err)
	}
	if _, err := repo.DeleteTag(uid, "他人标签"); !errors.Is(err, ErrTagNotFound) {
		t.Fatalf("delete other user tag: err=%v want ErrTagNotFound", err)
	}
	otherTags, _ := repo.ListTags(other.ID)
	if len(otherTags) != 1 || otherTags[0] != "他人标签" {
		t.Fatalf("other user tags = %v, want [他人标签]", otherTags)
	}
}

// TestProjectCRUD 创建、重命名冲突、删除后 draft.project_id 变 NULL。
func TestProjectCRUD(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	p, err := repo.CreateProject(uid, Project{Name: "我的项目", Intro: "简介"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if p.ID == 0 || p.Name != "我的项目" || p.Intro != "简介" {
		t.Fatalf("created project = %+v", p)
	}

	_, err = repo.CreateProject(uid, Project{Name: "我的项目", Intro: ""})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("create dup name: err=%v want ErrConflict", err)
	}

	d, err := repo.CreateDraft(uid, Draft{Slug: "p1", Title: "T", ProjectID: &p.ID})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	if d.ProjectID == nil || *d.ProjectID != p.ID {
		t.Fatalf("draft projectID = %v, want %d", d.ProjectID, p.ID)
	}
	renamed, err := repo.UpdateProject(uid, p.ID, UpdateProjectRequest{Name: strPtr("新项目名")})
	if err != nil || renamed.Name != "新项目名" {
		t.Fatalf("rename project: project=%+v err=%v", renamed, err)
	}
	dAfterRename, err := repo.GetDraft(uid, d.ID)
	if err != nil || dAfterRename.ProjectName == nil || *dAfterRename.ProjectName != "新项目名" {
		t.Fatalf("draft project name after rename = %v err=%v", dAfterRename.ProjectName, err)
	}
	otherProject, err := repo.CreateProject(uid, Project{Name: "另一个项目"})
	if err != nil {
		t.Fatalf("create other project: %v", err)
	}
	_, err = repo.UpdateProject(uid, otherProject.ID, UpdateProjectRequest{Name: strPtr("新项目名")})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("rename project to existing name: err=%v want ErrConflict", err)
	}

	if err := repo.DeleteProject(uid, p.ID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	d2, err := repo.GetDraft(uid, d.ID)
	if err != nil {
		t.Fatalf("get draft: %v", err)
	}
	if d2.ProjectID != nil {
		t.Fatalf("draft projectID after delete = %v, want nil", d2.ProjectID)
	}
}

// TestProjectReorder 排序。
func TestProjectReorder(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	p1, _ := repo.CreateProject(uid, Project{Name: "A"})
	p2, _ := repo.CreateProject(uid, Project{Name: "B"})
	p3, _ := repo.CreateProject(uid, Project{Name: "C"})

	if err := repo.ReorderProjects(uid, []ReorderItem{
		{ID: p3.ID, SortOrder: 1000},
		{ID: p1.ID, SortOrder: 2000},
		{ID: p2.ID, SortOrder: 3000},
	}); err != nil {
		t.Fatalf("reorder: %v", err)
	}

	list, _ := repo.ListProjects(uid)
	if len(list) != 3 || list[0].ID != p3.ID || list[1].ID != p1.ID || list[2].ID != p2.ID {
		t.Fatalf("reorder list = %+v", list)
	}
}

// TestDraftProjectAssignment SetDraftProject 切换/清除归属。
func TestDraftProjectAssignment(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	p1, _ := repo.CreateProject(uid, Project{Name: "P1"})
	p2, _ := repo.CreateProject(uid, Project{Name: "P2"})
	d, _ := repo.CreateDraft(uid, Draft{Slug: "a", Title: "A", ProjectID: &p1.ID})

	if err := repo.SetDraftProject(uid, d.ID, &p2.ID); err != nil {
		t.Fatalf("set to p2: %v", err)
	}
	d2, _ := repo.GetDraft(uid, d.ID)
	if d2.ProjectID == nil || *d2.ProjectID != p2.ID {
		t.Fatalf("draft projectID after switch = %v, want %d", d2.ProjectID, p2.ID)
	}

	if err := repo.SetDraftProject(uid, d.ID, nil); err != nil {
		t.Fatalf("clear project: %v", err)
	}
	d3, _ := repo.GetDraft(uid, d.ID)
	if d3.ProjectID != nil {
		t.Fatalf("draft projectID after clear = %v, want nil", d3.ProjectID)
	}
}

// TestPublicProjectListWithCount 公开列表计数只算已发布公开文章。
func TestPublicProjectListWithCount(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	p, _ := repo.CreateProject(uid, Project{Name: "P"})

	d1, _ := repo.CreateDraft(uid, Draft{Slug: "priv", Title: "Priv", Visibility: "private", ProjectID: &p.ID})
	publishForTest(t, repo, d1.ID)

	d2, _ := repo.CreateDraft(uid, Draft{Slug: "pub", Title: "Pub", Visibility: "public", ProjectID: &p.ID})
	publishForTest(t, repo, d2.ID)

	list, _ := repo.ListPublicProjectsWithCount()
	if len(list) != 1 || list[0].PostCount != 1 {
		t.Fatalf("public projects = %+v, want postCount=1", list)
	}
}

// TestListPublicPostsFilterByProject 按 projectId 过滤公开文章。
func TestListPublicPostsFilterByProject(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	p1, _ := repo.CreateProject(uid, Project{Name: "P1"})
	p2, _ := repo.CreateProject(uid, Project{Name: "P2"})

	d1, _ := repo.CreateDraft(uid, Draft{Slug: "a", Title: "A", Visibility: "public", ProjectID: &p1.ID})
	d2, _ := repo.CreateDraft(uid, Draft{Slug: "b", Title: "B", Visibility: "public", ProjectID: &p2.ID})
	publishForTest(t, repo, d1.ID)
	publishForTest(t, repo, d2.ID)

	all, _ := repo.ListPublishedPublic(nil)
	if len(all) != 2 {
		t.Fatalf("all = %d, want 2", len(all))
	}

	p1Posts, _ := repo.ListPublishedPublic(&p1.ID)
	if len(p1Posts) != 1 || p1Posts[0].Slug != "a" {
		t.Fatalf("p1 filter = %+v", p1Posts)
	}
}

// TestMigrateRewritesAssetURLs 存量正文 /assets/<id> 改写为 /media/<sha256>：
// /assets/1 与 /assets/12 并存时各自替换正确，不存在的 /assets/123 不受影响；
// 草稿正文、cover 与历史版本都改写；重复执行无变化。
func TestMigrateRewritesAssetURLs(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	sha1 := strings.Repeat("1", 64)
	sha12 := strings.Repeat("c", 64)
	for _, a := range []struct {
		id  int64
		sha string
	}{{1, sha1}, {12, sha12}} {
		if _, err := pg.Exec(
			`INSERT INTO blog_assets (id, user_id, sha256, filename, mime, size, staging_path)
			 VALUES ($1,$2,$3,'x.png','image/png',1,'/tmp/x.png')`, a.id, uid, a.sha,
		); err != nil {
			t.Fatalf("insert asset %d: %v", a.id, err)
		}
	}
	md := "![a](/api/v1/blog/assets/1) ![b](/api/v1/blog/assets/12)\n" +
		`<img src="/api/v1/blog/assets/1" alt="c"> ![d](/api/v1/blog/assets/123)`
	oldCover := "/api/v1/blog/assets/12"
	d, err := repo.CreateDraft(uid, Draft{Slug: "mig", Title: "T", Markdown: md, Cover: &oldCover})
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	want := "![a](/api/v1/blog/media/" + sha1 + ") ![b](/api/v1/blog/media/" + sha12 + ")\n" +
		`<img src="/api/v1/blog/media/` + sha1 + `" alt="c"> ![d](/api/v1/blog/assets/123)`
	wantCover := "/api/v1/blog/media/" + sha12

	check := func(round string) {
		t.Helper()
		var got, gotCover string
		if err := pg.QueryRow(`SELECT markdown, cover FROM blog_drafts WHERE id = $1`, d.ID).Scan(&got, &gotCover); err != nil {
			t.Fatalf("%s read draft: %v", round, err)
		}
		if got != want || gotCover != wantCover {
			t.Fatalf("%s draft markdown =\n%s\ncover = %s\nwant\n%s\ncover = %s", round, got, gotCover, want, wantCover)
		}
		if err := pg.QueryRow(`SELECT markdown, cover FROM blog_draft_versions WHERE draft_id = $1 AND version = 1`, d.ID).Scan(&got, &gotCover); err != nil {
			t.Fatalf("%s read version: %v", round, err)
		}
		if got != want || gotCover != wantCover {
			t.Fatalf("%s version markdown =\n%s\ncover = %s\nwant\n%s\ncover = %s", round, got, gotCover, want, wantCover)
		}
	}
	if err := db.MigrateBlog(pg); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	check("first")
	if err := db.MigrateBlog(pg); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
	check("second")
}

// TestCliTokenNameUniqueWhileActive 同账号未吊销同名冲突；吊销后可重建同名（部分唯一索引）。
func TestCliTokenNameUniqueWhileActive(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	tk, err := repo.CreateCliToken(uid, "mac", strings.Repeat("a", 64), "fbt_aaaaaaaa")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := repo.CreateCliToken(uid, "mac", strings.Repeat("b", 64), "fbt_bbbbbbbb"); !errors.Is(err, ErrCliTokenNameExists) {
		t.Fatalf("duplicate active name err = %v, want ErrCliTokenNameExists", err)
	}
	if _, err := repo.RevokeCliToken(uid, tk.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := repo.RevokeCliToken(uid, tk.ID); !errors.Is(err, ErrCliTokenNotFound) {
		t.Fatalf("revoke twice err = %v, want ErrCliTokenNotFound", err)
	}
	if _, err := repo.CreateCliToken(uid, "mac", strings.Repeat("c", 64), "fbt_cccccccc"); err != nil {
		t.Fatalf("recreate after revoke: %v", err)
	}
}

// TestReportsIsolationAndWeekAggregation 验证日报/周报与博客文章隔离、强制私有、以及周聚合查询。
func TestReportsIsolationAndWeekAggregation(t *testing.T) {
	pg := testDSN(t)
	defer pg.Close()
	truncateBlog(t, pg)
	uid, repo := newBlogUser(t, pg)

	// 1. 日报/周报禁止设为 public
	if _, err := repo.CreateDraft(uid, Draft{
		Slug:       "daily-2026-12-07",
		Title:      "2026-12-07 日报",
		Markdown:   "周一工作",
		Kind:       KindDaily,
		ReportDate: strPtr("2026-12-07"),
		Visibility: VisibilityPublic,
	}); !errors.Is(err, ErrReportVisibility) {
		t.Fatalf("public daily err = %v, want ErrReportVisibility", err)
	}

	// 2. 创建一篇博客文章、两篇同周日报、一篇周报（传周三日期自动归一化到周一 2026-12-07）
	post, err := repo.CreateDraft(uid, Draft{
		Slug:       "normal-post",
		Title:      "Normal Post",
		Markdown:   "searchable body",
		Visibility: VisibilityPublic,
	})
	if err != nil {
		t.Fatalf("create post: %v", err)
	}
	d1, err := repo.CreateDraft(uid, Draft{
		Slug:       "daily-2026-12-07",
		Title:      "2026-12-07 日报",
		Markdown:   "searchable daily 1",
		Kind:       KindDaily,
		ReportDate: strPtr("2026-12-07"),
	})
	if err != nil {
		t.Fatalf("create d1: %v", err)
	}
	d2, err := repo.CreateDraft(uid, Draft{
		Slug:       "daily-2026-12-09",
		Title:      "2026-12-09 日报",
		Markdown:   "daily 2",
		Kind:       KindDaily,
		ReportDate: strPtr("2026-12-09"),
	})
	if err != nil {
		t.Fatalf("create d2: %v", err)
	}
	w1, err := repo.CreateDraft(uid, Draft{
		Slug:       "weekly-2026-w50",
		Title:      "2026年第50周周报",
		Markdown:   "weekly summary",
		Kind:       KindWeekly,
		ReportDate: strPtr("2026-12-09"),
	})
	if err != nil {
		t.Fatalf("create w1: %v", err)
	}
	if w1.ReportDate == nil || *w1.ReportDate != "2026-12-07" {
		t.Fatalf("weekly reportDate = %v, want 2026-12-07", w1.ReportDate)
	}

	// 同日期重复日报触发冲突
	if _, err := repo.CreateDraft(uid, Draft{
		Slug:       "daily-2026-12-07-dup",
		Title:      "Dup",
		Kind:       KindDaily,
		ReportDate: strPtr("2026-12-07"),
	}); !errors.Is(err, ErrReportDateConflict) {
		t.Fatalf("dup date err = %v, want ErrReportDateConflict", err)
	}

	// 2b. 更新已有日报时同时传 kind + reportDate + visibility=private 不能触发 42601 多重赋值错误
	updatedD1, newVer, err := repo.UpdateDraft(uid, d1.ID, d1.Version, UpdateDraftRequest{
		Kind:        strPtr(KindDaily),
		ReportDate:  strPtr("2026-12-07"),
		Visibility:  strPtr(VisibilityPrivate),
		Markdown:    strPtr("searchable daily 1 updated"),
		BaseVersion: d1.Version,
	})
	if err != nil {
		t.Fatalf("update existing daily report: %v", err)
	}
	if newVer != d1.Version+1 || updatedD1.Visibility != VisibilityPrivate {
		t.Fatalf("unexpected updated daily: ver=%d vis=%s", newVer, updatedD1.Visibility)
	}

	// 发布全部文档
	for _, id := range []int64{post.ID, d1.ID, d2.ID, w1.ID} {
		if _, err := repo.PublishDraft(id, PublishRequest{}); err != nil {
			t.Fatalf("publish %d: %v", id, err)
		}
	}

	// 3. 博客公开、私有、admin-preview、搜索接口绝不能返回日报/周报
	pubList, err := repo.ListPublishedPublic(nil)
	if err != nil || len(pubList) != 1 || pubList[0].Slug != "normal-post" {
		t.Fatalf("ListPublishedPublic = %+v, want only normal-post", pubList)
	}
	allPosts, err := repo.ListAllPublished()
	if err != nil || len(allPosts) != 1 || allPosts[0].Slug != "normal-post" {
		t.Fatalf("ListAllPublished = %+v, want only normal-post", allPosts)
	}
	privPosts, err := repo.ListPublishedPrivate(uid)
	if err != nil || len(privPosts) != 0 {
		t.Fatalf("ListPublishedPrivate = %+v, want empty (reports excluded)", privPosts)
	}
	searchRes, total, err := repo.SearchPublic("searchable", nil, 10, 0)
	if err != nil || total != 1 || len(searchRes) != 1 || searchRes[0].Slug != "normal-post" {
		t.Fatalf("SearchPublic = (%+v, %d, %v), want only normal-post", searchRes, total, err)
	}

	// 4. GetReportWeek 聚合周报 + 本周日报
	wk, err := repo.GetReportWeek("2026-12-07", "2026-12-13", false)
	if err != nil {
		t.Fatalf("GetReportWeek: %v", err)
	}
	if wk.Weekly == nil || wk.Weekly.Slug != "weekly-2026-w50" {
		t.Fatalf("wk.Weekly = %+v, want weekly-2026-w50", wk.Weekly)
	}
	if len(wk.Dailies) != 2 || wk.Dailies[0].Slug != "daily-2026-12-07" || wk.Dailies[1].Slug != "daily-2026-12-09" {
		t.Fatalf("wk.Dailies = %+v, want 2 dailies in ascending order", wk.Dailies)
	}
}
