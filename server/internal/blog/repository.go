package blog

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
	"golang.org/x/crypto/bcrypt"
)

type Repository struct {
	db *sql.DB
}

func NewRepository(db *sql.DB) *Repository {
	return &Repository{db: db}
}

// ==================== BlogUser ====================

func (r *Repository) FindByUsernameActive(username string) (*BlogUser, error) {
	u := &BlogUser{}
	err := r.db.QueryRow(
		`SELECT id, username, password_hash, is_enabled, token_version, deleted_at, created_at, updated_at
		 FROM blog_users WHERE username = $1 AND deleted_at IS NULL`,
		username,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return u, nil
}

// FindActiveByID 供中间件使用：账号必须存在、未删除。is_enabled 与 token_version
// 由调用方（中间件）进一步校验。
func (r *Repository) FindActiveByID(id int64) (*BlogUser, error) {
	u := &BlogUser{}
	err := r.db.QueryRow(
		`SELECT id, username, password_hash, is_enabled, token_version, deleted_at, created_at, updated_at
		 FROM blog_users WHERE id = $1 AND deleted_at IS NULL`,
		id,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return u, nil
}

// FindByID 用于 admin 查看（含已停用但未删除的账号）。
func (r *Repository) FindByID(id int64) (*BlogUser, error) {
	u := &BlogUser{}
	err := r.db.QueryRow(
		`SELECT id, username, password_hash, is_enabled, token_version, deleted_at, created_at, updated_at
		 FROM blog_users WHERE id = $1`,
		id,
	).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		return nil, err
	}
	return u, nil
}

func (r *Repository) ListUsers() ([]BlogUser, error) {
	rows, err := r.db.Query(
		`SELECT id, username, is_enabled, token_version, deleted_at, created_at, updated_at
		 FROM blog_users ORDER BY id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BlogUser{}
	for rows.Next() {
		var u BlogUser
		if err := rows.Scan(&u.ID, &u.Username, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (r *Repository) Create(username, password string) (*BlogUser, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, fmt.Errorf("hash: %w", err)
	}
	u := &BlogUser{}
	err = r.db.QueryRow(
		`INSERT INTO blog_users (username, password_hash)
		 VALUES ($1, $2)
		 RETURNING id, username, is_enabled, token_version, deleted_at, created_at, updated_at`,
		username, string(hash),
	).Scan(&u.ID, &u.Username, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrUserExists
		}
		return nil, err
	}
	return u, nil
}

// UpdateProfile 改用户名/启停。停用时递增 token_version 使现有令牌立即失效。
func (r *Repository) UpdateProfile(id int64, username *string, isEnabled *bool) (*BlogUser, error) {
	sets := []string{}
	args := []any{}
	n := 1
	if username != nil {
		sets = append(sets, fmt.Sprintf("username = $%d", n))
		args = append(args, *username)
		n++
	}
	if isEnabled != nil {
		sets = append(sets, fmt.Sprintf("is_enabled = $%d", n))
		args = append(args, *isEnabled)
		n++
		// 停用时令牌立即失效
		if !*isEnabled {
			sets = append(sets, "token_version = token_version + 1")
		}
	}
	if len(sets) == 0 {
		return r.FindByID(id)
	}
	sets = append(sets, "updated_at = NOW()")
	args = append(args, id)
	u := &BlogUser{}
	err := r.db.QueryRow(
		fmt.Sprintf(
			`UPDATE blog_users SET %s WHERE id = $%d AND deleted_at IS NULL
			 RETURNING id, username, is_enabled, token_version, deleted_at, created_at, updated_at`,
			strings.Join(sets, ", "), n,
		),
		args...,
	).Scan(&u.ID, &u.Username, &u.IsEnabled, &u.TokenVersion, &u.DeletedAt, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrUserExists
		}
		return nil, err
	}
	return u, nil
}

// UpdatePassword 重置密码并递增 token_version（使旧令牌失效，强制重新登录）。
func (r *Repository) UpdatePassword(id int64, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash: %w", err)
	}
	res, err := r.db.Exec(
		`UPDATE blog_users SET password_hash = $1, token_version = token_version + 1, updated_at = NOW()
		 WHERE id = $2 AND deleted_at IS NULL`,
		string(hash), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SoftDelete 软删除账号：递增 token_version 使现有令牌立即失效，草稿/版本/审计保留。
func (r *Repository) SoftDelete(id int64) error {
	res, err := r.db.Exec(
		`UPDATE blog_users SET deleted_at = NOW(), token_version = token_version + 1, is_enabled = FALSE, updated_at = NOW()
		 WHERE id = $1 AND deleted_at IS NULL`,
		id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrUserNotFound
	}
	return nil
}

func (r *Repository) VerifyPassword(u *BlogUser, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password))
}

// ==================== Draft ====================

const draftCols = "d.id, d.user_id, d.slug, d.title, d.description, d.tags, d.cover, d.markdown, d.status, d.visibility, d.kind, to_char(d.report_date, 'YYYY-MM-DD') AS report_date, d.version, d.published_commit_sha, d.published_version, d.published_at, d.scheduled_publish_at, d.created_at, d.updated_at, d.project_id, p.name AS project_name"

// draftRetCols 是 blog_drafts 表本身的列（无前缀/无 JOIN），用于 INSERT/UPDATE RETURNING
// 后在应用层补 project_id 再去查 project_name。
const draftRetCols = "id, user_id, slug, title, description, tags, cover, markdown, status, visibility, kind, to_char(report_date, 'YYYY-MM-DD'), version, published_commit_sha, published_version, published_at, scheduled_publish_at, created_at, updated_at, project_id"

func scanDraft(sc func(...any) error) (*Draft, error) {
	d := &Draft{}
	err := sc(&d.ID, &d.UserID, &d.Slug, &d.Title, &d.Description, pq.Array(&d.Tags),
		&d.Cover, &d.Markdown, &d.Status, &d.Visibility, &d.Kind, &d.ReportDate, &d.Version, &d.PublishedCommitSha, &d.PublishedVersion, &d.PublishedAt, &d.ScheduledPublishAt, &d.CreatedAt, &d.UpdatedAt, &d.ProjectID, &d.ProjectName)
	if err != nil {
		return nil, err
	}
	if d.Tags == nil {
		d.Tags = []string{}
	}
	// 派生：已发布但本地版本超过已发布版本 → 有未发布修改。
	if d.Status == StatusPublished && (d.PublishedVersion == nil || d.Version > *d.PublishedVersion) {
		d.HasUnpublishedChanges = true
	}
	return d, nil
}

// scanDraftRet 扫描仅 blog_drafts 表自身列（无 JOIN），再补 projectName。
func (r *Repository) scanDraftRet(sc func(...any) error) (*Draft, error) {
	d := &Draft{}
	err := sc(&d.ID, &d.UserID, &d.Slug, &d.Title, &d.Description, pq.Array(&d.Tags),
		&d.Cover, &d.Markdown, &d.Status, &d.Visibility, &d.Kind, &d.ReportDate, &d.Version, &d.PublishedCommitSha, &d.PublishedVersion, &d.PublishedAt, &d.ScheduledPublishAt, &d.CreatedAt, &d.UpdatedAt, &d.ProjectID)
	if err != nil {
		return nil, err
	}
	if d.Tags == nil {
		d.Tags = []string{}
	}
	if d.Status == StatusPublished && (d.PublishedVersion == nil || d.Version > *d.PublishedVersion) {
		d.HasUnpublishedChanges = true
	}
	// 补 projectName
	if d.ProjectID != nil {
		_ = r.db.QueryRow(`SELECT name FROM blog_projects WHERE id = $1`, *d.ProjectID).Scan(&d.ProjectName)
	}
	return d, nil
}

func (r *Repository) ListDrafts(userID int64) ([]Draft, error) {
	return r.ListDraftsByKind(userID, "")
}

func (r *Repository) ListDraftsByKind(userID int64, kind string) ([]Draft, error) {
	where, args := kindWhereClause("d.user_id = $1", []any{userID}, kind)
	rows, err := r.db.Query(
		`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id WHERE `+where+` ORDER BY COALESCE(d.report_date, d.updated_at::date) DESC, d.updated_at DESC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Draft{}
	for rows.Next() {
		d, err := scanDraft(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// ListAllDrafts 返回所有用户的草稿（含已发布），供 admin 在 Studio 列表查看。
// 不带 user_id 过滤；调用方需保证当前用户是 admin。
func (r *Repository) ListAllDrafts() ([]Draft, error) {
	return r.ListAllDraftsByKind("")
}

func (r *Repository) ListAllDraftsByKind(kind string) ([]Draft, error) {
	where, args := kindWhereClause("1=1", nil, kind)
	rows, err := r.db.Query(
		`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id WHERE `+where+` ORDER BY COALESCE(d.report_date, d.updated_at::date) DESC, d.updated_at DESC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Draft{}
	for rows.Next() {
		d, err := scanDraft(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func kindWhereClause(baseWhere string, baseArgs []any, kind string) (string, []any) {
	switch kind {
	case KindPost, KindDaily, KindWeekly:
		idx := len(baseArgs) + 1
		return baseWhere + fmt.Sprintf(" AND d.kind = $%d", idx), append(baseArgs, kind)
	case "report":
		return baseWhere + " AND d.kind IN ('daily', 'weekly')", baseArgs
	default:
		return baseWhere, baseArgs
	}
}

func (r *Repository) GetDraft(userID, id int64) (*Draft, error) {
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id WHERE d.id = $1 AND d.user_id = $2`,
			id, userID,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	return d, nil
}

// GetDraftByID 不带 user 过滤，供发布/撤回 job 处理使用（job 已通过接口鉴权）。
func (r *Repository) GetDraftByID(id int64) (*Draft, error) {
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id WHERE d.id = $1`,
			id,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	return d, nil
}

func (r *Repository) CreateDraft(userID int64, d Draft) (*Draft, error) {
	if !ValidSlug(d.Slug) {
		return nil, fmt.Errorf("invalid slug")
	}
	kind := d.Kind
	if kind == "" {
		kind = KindPost
	}
	reportDate, err := NormalizeReportDate(kind, d.ReportDate)
	if err != nil {
		return nil, err
	}
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	vis := d.Visibility
	if vis == "" {
		vis = VisibilityPrivate
	}
	projectID := d.ProjectID
	if kind != KindPost {
		if vis == VisibilityPublic {
			return nil, ErrReportVisibility
		}
		vis = VisibilityPrivate
		projectID = nil
	}
	out, err := r.scanDraftRet(func(dst ...any) error {
		return r.db.QueryRow(
			`INSERT INTO blog_drafts (user_id, slug, title, description, tags, cover, markdown, status, visibility, kind, report_date, project_id)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,'draft',$8,$9,$10::date,$11)
			 RETURNING `+draftRetCols,
			userID, d.Slug, d.Title, d.Description, pq.Array(tags), d.Cover, d.Markdown, vis, kind, reportDate, projectID,
		).Scan(dst...)
	})
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			if pqErr.Constraint == "uq_blog_drafts_user_kind_report_date" {
				return nil, ErrReportDateConflict
			}
			return nil, ErrConflict // slug 唯一冲突也用 409
		}
		return nil, err
	}
	// 新建草稿保存 v1 检查点。
	_ = r.insertCheckpoint(out)
	_ = r.EnsureTags(userID, out.Tags)
	return out, nil
}

// buildUpdateDraftSets 构造 UpdateDraft 的 SET 子句与参数，保证每个列名最多出现一次，
// 并强制日报/周报为 private 且 project_id=NULL。
func buildUpdateDraftSets(curKind string, curReportDate *string, req UpdateDraftRequest) ([]string, []any, error) {
	sets := []string{"version = version + 1", "updated_at = NOW()"}
	args := []any{}
	n := 1
	add := func(col, expr string, val any) {
		if expr == "" {
			expr = fmt.Sprintf("$%d", n)
		} else {
			expr = fmt.Sprintf(expr, n)
		}
		sets = append(sets, fmt.Sprintf("%s = %s", col, expr))
		args = append(args, val)
		n++
	}

	effKind := curKind
	if req.Kind != nil && *req.Kind != "" {
		effKind = *req.Kind
	}
	if effKind != KindPost && req.Visibility != nil && *req.Visibility == VisibilityPublic {
		return nil, nil, ErrReportVisibility
	}
	if req.Kind != nil || req.ReportDate != nil {
		rawDate := curReportDate
		if req.ReportDate != nil {
			rawDate = req.ReportDate
		}
		normDate, err := NormalizeReportDate(effKind, rawDate)
		if err != nil {
			return nil, nil, err
		}
		add("kind", "", effKind)
		if normDate == nil {
			sets = append(sets, "report_date = NULL")
		} else {
			add("report_date", "$%d::date", *normDate)
		}
	}
	if req.Slug != nil {
		if !ValidSlug(*req.Slug) {
			return nil, nil, fmt.Errorf("invalid slug")
		}
		add("slug", "", *req.Slug)
	}
	if req.Title != nil {
		add("title", "", *req.Title)
	}
	if req.Description != nil {
		add("description", "", *req.Description)
	}
	if req.Tags != nil {
		tags := req.Tags
		if tags == nil {
			tags = []string{}
		}
		add("tags", "", pq.Array(tags))
	}
	if req.Cover != nil {
		add("cover", "", *req.Cover)
	}
	if req.Markdown != nil {
		add("markdown", "", *req.Markdown)
	}
	if effKind != KindPost && (req.Kind != nil || req.ReportDate != nil || req.Visibility != nil || req.ProjectID != nil) {
		sets = append(sets, "visibility = '"+VisibilityPrivate+"'", "project_id = NULL")
	} else {
		if req.Visibility != nil && (*req.Visibility == VisibilityPublic || *req.Visibility == VisibilityPrivate) {
			add("visibility", "", *req.Visibility)
		}
		if req.ProjectID != nil {
			add("project_id", "", *req.ProjectID)
		}
	}
	return sets, args, nil
}

// UpdateDraft 乐观锁：必须提交 baseVersion；WHERE version = baseVersion。
// 成功后 version+1。版本快照按检查点策略（≥5min）异步创建，不再每次保存都写。
func (r *Repository) UpdateDraft(userID, id, baseVersion int64, req UpdateDraftRequest) (*Draft, int64, error) {
	curKind := KindPost
	var curReportDate *string
	// 当涉及 kind/reportDate/projectId 变更或尝试设 visibility 时，读取当前 kind/report_date 做约束校验。
	if req.Kind != nil || req.ReportDate != nil || req.ProjectID != nil || req.Visibility != nil {
		if err := r.db.QueryRow(
			`SELECT kind, to_char(report_date, 'YYYY-MM-DD') FROM blog_drafts WHERE id = $1 AND user_id = $2`,
			id, userID,
		).Scan(&curKind, &curReportDate); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, 0, ErrDraftNotFound
			}
			return nil, 0, err
		}
	}
	sets, args, err := buildUpdateDraftSets(curKind, curReportDate, req)
	if err != nil {
		return nil, 0, err
	}
	n := len(args) + 1
	args = append(args, id, userID, baseVersion) // $n, $n+1, $n+2

	d, err := r.scanDraftRet(func(dst ...any) error {
		return r.db.QueryRow(
			fmt.Sprintf(
				`UPDATE blog_drafts SET %s WHERE id = $%d AND user_id = $%d AND version = $%d
				 RETURNING `+draftRetCols,
				strings.Join(sets, ", "), n, n+1, n+2,
			),
			args...,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			var serverVersion int64
			_ = r.db.QueryRow(`SELECT version FROM blog_drafts WHERE id = $1 AND user_id = $2`, id, userID).Scan(&serverVersion)
			if serverVersion == 0 {
				return nil, 0, ErrDraftNotFound
			}
			return nil, serverVersion, ErrConflict
		}
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			if pqErr.Constraint == "uq_blog_drafts_user_kind_report_date" {
				return nil, 0, ErrReportDateConflict
			}
			var serverVersion int64
			_ = r.db.QueryRow(`SELECT version FROM blog_drafts WHERE id = $1 AND user_id = $2`, id, userID).Scan(&serverVersion)
			return nil, serverVersion, ErrConflict
		}
		return nil, 0, err
	}
	// 检查点策略：距上一个快照≥5min 才自动创建，避免每次保存都写快照。
	_ = r.maybeCheckpoint(d)
	if req.Tags != nil {
		_ = r.EnsureTags(userID, d.Tags)
	}
	return d, d.Version, nil
}

// checkpointInterval 自动检查点的最小间隔。
const checkpointInterval = 5 * time.Minute

// maybeCheckpoint 距上一个快照≥checkpointInterval 或无快照时创建一个。
func (r *Repository) maybeCheckpoint(d *Draft) error {
	var last sql.NullTime
	if err := r.db.QueryRow(
		`SELECT MAX(created_at) FROM blog_draft_versions WHERE draft_id = $1`, d.ID,
	).Scan(&last); err != nil {
		return err
	}
	if last.Valid && time.Since(last.Time) < checkpointInterval {
		return nil
	}
	return r.insertCheckpoint(d)
}

// CreateCheckpoint 为草稿当前内容显式创建检查点（手动保存版本、发布前、恢复后）。
func (r *Repository) CreateCheckpoint(d *Draft) error {
	return r.insertCheckpoint(d)
}

// insertCheckpoint 插入当前草稿状态的快照，(draft_id,version) 冲突则跳过，保留最新 10 条及发布快照。
func (r *Repository) insertCheckpoint(d *Draft) error {
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	if _, err := r.db.Exec(
		`INSERT INTO blog_draft_versions (draft_id, version, title, description, tags, cover, markdown)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT (draft_id, version) DO NOTHING`,
		d.ID, d.Version, d.Title, d.Description, pq.Array(tags), d.Cover, d.Markdown,
	); err != nil {
		return err
	}
	return trimVersionsTx(r.db, d.ID)
}

// trimVersions 保留单篇最近 10 个版本快照和当前发布版本。
func trimVersions(tx *sql.Tx, draftID int64) error {
	_, err := tx.Exec(
		`DELETE FROM blog_draft_versions WHERE draft_id = $1 AND version IS DISTINCT FROM (SELECT published_version FROM blog_drafts WHERE id=$1) AND id NOT IN (
			SELECT id FROM blog_draft_versions WHERE draft_id = $1 ORDER BY version DESC LIMIT 10)`,
		draftID,
	)
	return err
}

func (r *Repository) DeleteDraft(userID, id int64) error {
	res, err := r.db.Exec(`DELETE FROM blog_drafts WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrDraftNotFound
	}
	return nil
}

// SetDraftStatus 更新发布状态（不触版本号和草稿修改时间）。
func (r *Repository) SetDraftStatus(id int64, status string) error {
	_, err := r.db.Exec(`UPDATE blog_drafts SET status = $1 WHERE id = $2`, status, id)
	return err
}

// PublishDraft 同步发布或定时发布。
//   - req.ScheduledPublishAt != nil：定时发布，只写 scheduled_publish_at，status 保持 draft
//   - req.ScheduledPublishAt == nil：立即发布，status=published、published_version=version、
//     published_at 使用显式值，否则保留已有值或 NOW()、scheduled_publish_at=NULL
//
// 可选更新 visibility/project_id/tags（nil 字段保持原值）。返回最新草稿。
func (r *Repository) PublishDraft(id int64, req PublishRequest) (*Draft, error) {
	sets := []string{}
	args := []any{}
	n := 1
	add := func(col string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, n))
		args = append(args, val)
		n++
	}
	if req.Visibility != nil && (*req.Visibility == VisibilityPublic || *req.Visibility == VisibilityPrivate) {
		add("visibility", *req.Visibility)
	}
	if req.ProjectID != nil {
		add("project_id", *req.ProjectID)
	}
	if req.Tags != nil {
		tags := req.Tags
		if tags == nil {
			tags = []string{}
		}
		add("tags", pq.Array(tags))
	}
	if req.ScheduledPublishAt != nil {
		add("scheduled_publish_at", *req.ScheduledPublishAt)
	} else {
		sets = append(sets, "status = '"+StatusPublished+"'", "published_version = version")
		if req.PublishedAt != nil {
			add("published_at", *req.PublishedAt)
			if req.SyncCreatedAt {
				add("created_at", *req.PublishedAt)
			}
		} else {
			sets = append(sets, "published_at = COALESCE(published_at, NOW())")
		}
		sets = append(sets, "scheduled_publish_at = NULL")
	}
	args = append(args, id)

	d, err := r.scanDraftRet(func(dst ...any) error {
		return r.db.QueryRow(
			fmt.Sprintf(
				`UPDATE blog_drafts SET %s WHERE id = $%d RETURNING `+draftRetCols,
				strings.Join(sets, ", "), n,
			),
			args...,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if req.Tags != nil {
		_ = r.EnsureTags(d.UserID, d.Tags)
	}
	return d, nil
}

// UpdatePublishedAt 修改本人已发布过文章的发布时间，可选同步草稿创建时间。
func (r *Repository) UpdatePublishedAt(userID, id int64, publishedAt time.Time, syncCreatedAt bool) (*Draft, time.Time, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, time.Time{}, err
	}
	defer tx.Rollback() //nolint:errcheck

	var oldPublishedAt *time.Time
	if err := tx.QueryRow(
		`SELECT published_at FROM blog_drafts WHERE id = $1 AND user_id = $2 FOR UPDATE`,
		id, userID,
	).Scan(&oldPublishedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, time.Time{}, ErrDraftNotFound
		}
		return nil, time.Time{}, err
	}
	if oldPublishedAt == nil {
		return nil, time.Time{}, ErrDraftNeverPublished
	}

	setClause := "published_at = $1"
	if syncCreatedAt {
		setClause += ", created_at = $1"
	}
	d, err := r.scanDraftRet(func(dst ...any) error {
		return tx.QueryRow(
			`UPDATE blog_drafts SET `+setClause+` WHERE id = $2 AND user_id = $3 RETURNING `+draftRetCols,
			publishedAt, id, userID,
		).Scan(dst...)
	})
	if err != nil {
		return nil, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return nil, time.Time{}, err
	}
	return d, *oldPublishedAt, nil
}

// PublishScheduledDrafts 提升所有到点的定时草稿为已发布。
// 由后台 scheduler 周期调用。返回受影响的草稿 ID 列表。
func (r *Repository) PublishScheduledDrafts() ([]int64, error) {
	rows, err := r.db.Query(
		`SELECT id FROM blog_drafts
		 WHERE status = $1 AND scheduled_publish_at IS NOT NULL AND scheduled_publish_at <= NOW()
		 ORDER BY scheduled_publish_at ASC
		 FOR UPDATE`,
		StatusDraft,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	published := make([]int64, 0, len(ids))
	for _, id := range ids {
		_, err := r.scanDraftRet(func(dst ...any) error {
			return r.db.QueryRow(
				`UPDATE blog_drafts
				 SET status = $1, published_version = version,
				     published_at = COALESCE(published_at, NOW()),
				     scheduled_publish_at = NULL
				 WHERE id = $2 AND status = $3
				 RETURNING `+draftRetCols,
				StatusPublished, id, StatusDraft,
			).Scan(dst...)
		})
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return published, err
		}
		published = append(published, id)
	}
	return published, nil
}

func (r *Repository) EnsureTags(userID int64, tags []string) error {
	for _, raw := range tags {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, err := r.db.Exec(
			`INSERT INTO blog_tags (user_id, name)
			 VALUES ($1, $2)
			 ON CONFLICT (user_id, name) DO NOTHING`,
			userID, name,
		); err != nil {
			return err
		}
	}
	return nil
}

// CreateTag 在独立标签表中为当前用户新增标签。
func (r *Repository) CreateTag(userID int64, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("tag name cannot be empty")
	}
	_, err := r.db.Exec(
		`INSERT INTO blog_tags (user_id, name) VALUES ($1, $2)`,
		userID, name,
	)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return "", ErrConflict
		}
		return "", err
	}
	return name, nil
}

// ListTags 列出当前用户所有标签（包含零文章使用的独立标签与草稿标签），按名称升序排列。
func (r *Repository) ListTags(userID int64) ([]string, error) {
	rows, err := r.db.Query(
		`SELECT tag FROM (
			SELECT name AS tag FROM blog_tags WHERE user_id = $1
			UNION
			SELECT DISTINCT unnest(tags) AS tag FROM blog_drafts WHERE user_id = $1
		) t
		WHERE trim(tag) <> ''
		ORDER BY tag`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tags []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	if tags == nil {
		tags = []string{}
	}
	return tags, rows.Err()
}

// RenameTag 全局重命名当前用户的标签，并同步独立标签表与历史版本，确保已发布快照立即生效。
func (r *Repository) RenameTag(userID int64, oldName, newName string) (int64, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	var oldExists bool
	if err := tx.QueryRow(
		`SELECT EXISTS(
			SELECT 1 FROM blog_tags WHERE user_id = $1 AND name = $2
			UNION ALL
			SELECT 1 FROM blog_drafts WHERE user_id = $1 AND $2 = ANY(tags)
		)`,
		userID, oldName,
	).Scan(&oldExists); err != nil {
		return 0, err
	}
	if !oldExists {
		return 0, ErrTagNotFound
	}

	var newExists bool
	if err := tx.QueryRow(
		`SELECT EXISTS(
			SELECT 1 FROM blog_tags WHERE user_id = $1 AND name = $2
			UNION ALL
			SELECT 1 FROM blog_drafts WHERE user_id = $1 AND $2 = ANY(tags)
			UNION ALL
			SELECT 1 FROM blog_draft_versions v
			JOIN blog_drafts d ON d.id = v.draft_id
			WHERE d.user_id = $1 AND $2 = ANY(v.tags)
		)`,
		userID, newName,
	).Scan(&newExists); err != nil {
		return 0, err
	}
	if newExists {
		return 0, ErrConflict
	}

	if _, err := tx.Exec(
		`INSERT INTO blog_tags (user_id, name)
		 VALUES ($1, $2)
		 ON CONFLICT (user_id, name) DO NOTHING`,
		userID, newName,
	); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`DELETE FROM blog_tags WHERE user_id = $1 AND name = $2`,
		userID, oldName,
	); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(
		`UPDATE blog_draft_versions v
		 SET tags = array_replace(v.tags, $1, $2)
		 FROM blog_drafts d
		 WHERE v.draft_id = d.id AND d.user_id = $3 AND $1 = ANY(v.tags)`,
		oldName, newName, userID,
	); err != nil {
		return 0, err
	}
	res, err := tx.Exec(
		`UPDATE blog_drafts
		 SET tags = array_replace(tags, $1, $2), updated_at = NOW()
		 WHERE user_id = $3 AND $1 = ANY(tags)`,
		oldName, newName, userID,
	)
	if err != nil {
		return 0, err
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

// DeleteTag 彻底删除标签：从 blog_tags 目录表、当前草稿及历史版本中完全移除。
func (r *Repository) DeleteTag(userID int64, name string) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, fmt.Errorf("tag name cannot be empty")
	}
	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck

	var exists bool
	if err := tx.QueryRow(
		`SELECT EXISTS(
			SELECT 1 FROM blog_tags WHERE user_id = $1 AND name = $2
			UNION ALL
			SELECT 1 FROM blog_drafts WHERE user_id = $1 AND $2 = ANY(tags)
			UNION ALL
			SELECT 1 FROM blog_draft_versions v
			JOIN blog_drafts d ON d.id = v.draft_id
			WHERE d.user_id = $1 AND $2 = ANY(v.tags)
		)`,
		userID, name,
	).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, ErrTagNotFound
	}

	if _, err := tx.Exec(
		`DELETE FROM blog_tags WHERE user_id = $1 AND name = $2`,
		userID, name,
	); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(
		`UPDATE blog_draft_versions v
		 SET tags = array_remove(v.tags, $1)
		 FROM blog_drafts d
		 WHERE v.draft_id = d.id AND d.user_id = $2 AND $1 = ANY(v.tags)`,
		name, userID,
	); err != nil {
		return 0, err
	}

	res, err := tx.Exec(
		`UPDATE blog_drafts
		 SET tags = array_remove(tags, $1), updated_at = NOW()
		 WHERE user_id = $2 AND $1 = ANY(tags)`,
		name, userID,
	)
	if err != nil {
		return 0, err
	}
	updated, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updated, nil
}

// UnpublishDraft 撤回：status=draft（保留 visibility、published_at、published_version）。
func (r *Repository) UnpublishDraft(id int64) (*Draft, error) {
	d, err := r.scanDraftRet(func(dst ...any) error {
		return r.db.QueryRow(
			`UPDATE blog_drafts SET status = $1 WHERE id = $2 RETURNING `+draftRetCols,
			StatusDraft, id,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	return d, nil
}

// ==================== 公开 / 私有读 ====================

// summaryCols 是列表场景的精简列：不含 markdown 正文。（含 project 信息）
const summaryCols = "d.id, d.slug, d.title, d.description, d.tags, d.cover, d.status, d.visibility, d.kind, to_char(d.report_date, 'YYYY-MM-DD') AS report_date, d.version, d.published_at, d.scheduled_publish_at, d.updated_at, d.project_id, p.name AS project_name"

func scanDraftSummary(sc func(...any) error) (*DraftSummary, error) {
	s := &DraftSummary{}
	err := sc(&s.ID, &s.Slug, &s.Title, &s.Description, pq.Array(&s.Tags),
		&s.Cover, &s.Status, &s.Visibility, &s.Kind, &s.ReportDate, &s.Version, &s.PublishedAt, &s.ScheduledPublishAt, &s.UpdatedAt, &s.ProjectID, &s.ProjectName)
	if err != nil {
		return nil, err
	}
	if s.Tags == nil {
		s.Tags = []string{}
	}
	return s, nil
}

// ListPublishedPublic 列出所有公开已发布博客文章（排除 daily/weekly），按首次发布时间倒序。可选 projectID 过滤。
func (r *Repository) ListPublishedPublic(projectID *int64) ([]DraftSummary, error) {
	where := `d.kind = 'post' AND d.visibility = $1 AND d.status = $2`
	args := []any{VisibilityPublic, StatusPublished}
	if projectID != nil {
		where += ` AND d.project_id = $3`
		args = append(args, *projectID)
	}
	rows, err := r.db.Query(
		`SELECT `+summaryCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE `+where+` ORDER BY d.published_at DESC, d.id DESC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DraftSummary{}
	for rows.Next() {
		s, err := scanDraftSummary(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// ListAllPublished 列出所有已发布博客文章（公开+私有，排除 daily/weekly）。
// 供 admin 预览使用；普通用户不可访问此路径（路由层 AdminRequired 已挡）。
func (r *Repository) ListAllPublished() ([]DraftSummary, error) {
	rows, err := r.db.Query(
		`SELECT `+summaryCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE d.kind = 'post' AND d.status = $1
		 ORDER BY d.published_at DESC, d.id DESC`,
		StatusPublished,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DraftSummary{}
	for rows.Next() {
		s, err := scanDraftSummary(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// GetPublishedPublicBySlug 取单篇公开已发布文档（含 markdown 正文）。
// 正文从 blog_draft_versions 中 published_version 对应的快照读取，
// 防止草稿编辑自动保存后，公开读取直接命中草稿行的新 markdown。
func (r *Repository) GetPublishedPublicBySlug(slug string) (*Draft, error) {
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
			 WHERE d.kind = 'post' AND d.slug = $1 AND d.visibility = $2 AND d.status = $3`,
			slug, VisibilityPublic, StatusPublished,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if err := r.applyPublishedSnapshot(d); err != nil {
		return nil, err
	}
	return d, nil
}

// GetPublishedBySlug 按 slug 取单篇已发布文档（不限 visibility/user，含 markdown 正文）。
// 供 admin 预览使用。正文同样从 published_version 快照读取，与公开读取口径一致。
func (r *Repository) GetPublishedBySlug(slug string) (*Draft, error) {
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
			 WHERE d.kind = 'post' AND d.slug = $1 AND d.status = $2`,
			slug, StatusPublished,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if err := r.applyPublishedSnapshot(d); err != nil {
		return nil, err
	}
	return d, nil
}

// SearchPublic 全文搜索公开已发布博客文章（首版 ILIKE，排除 daily/weekly）。返回 (结果, 总数)。可选 projectID 过滤。
func (r *Repository) SearchPublic(q string, projectID *int64, limit, offset int) ([]DraftSummary, int, error) {
	pattern := "%" + q + "%"
	where := `d.kind = 'post' AND d.visibility = $1 AND d.status = $2 AND (d.title ILIKE $3 OR d.description ILIKE $3 OR COALESCE(pub.markdown,d.markdown) ILIKE $3)`
	args := []any{VisibilityPublic, StatusPublished, pattern}
	if projectID != nil {
		where += fmt.Sprintf(` AND d.project_id = $%d`, len(args)+1)
		args = append(args, *projectID)
	}
	args = append(args, limit, offset)
	rows, err := r.db.Query(
		`SELECT `+summaryCols+` FROM blog_drafts d LEFT JOIN blog_draft_versions pub ON pub.draft_id=d.id AND pub.version=d.published_version LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE `+where+` ORDER BY d.published_at DESC, d.id DESC
		 LIMIT $`+fmt.Sprintf("%d", len(args)-1)+` OFFSET $`+fmt.Sprintf("%d", len(args)),
		args...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []DraftSummary{}
	for rows.Next() {
		s, err := scanDraftSummary(rows.Scan)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *s)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var total int
	countWhere := `d.kind = 'post' AND d.visibility = $1 AND d.status = $2 AND (d.title ILIKE $3 OR d.description ILIKE $3 OR COALESCE(pub.markdown,d.markdown) ILIKE $3)`
	countArgs := []any{VisibilityPublic, StatusPublished, pattern}
	if projectID != nil {
		countWhere += fmt.Sprintf(` AND d.project_id = $%d`, len(countArgs)+1)
		countArgs = append(countArgs, *projectID)
	}
	if err := r.db.QueryRow(
		`SELECT COUNT(*) FROM blog_drafts d LEFT JOIN blog_draft_versions pub ON pub.draft_id=d.id AND pub.version=d.published_version WHERE `+countWhere,
		countArgs...,
	).Scan(&total); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ListPublishedPrivate 列出本人私有已发布博客文章（排除 daily/weekly），按首次发布时间倒序。
func (r *Repository) ListPublishedPrivate(userID int64) ([]DraftSummary, error) {
	rows, err := r.db.Query(
		`SELECT `+summaryCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE d.kind = 'post' AND d.user_id = $1 AND d.visibility = $2 AND d.status = $3
		 ORDER BY d.published_at DESC, d.id DESC`,
		userID, VisibilityPrivate, StatusPublished,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DraftSummary{}
	for rows.Next() {
		s, err := scanDraftSummary(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *s)
	}
	return out, rows.Err()
}

// GetPublishedPrivateBySlug 取本人私有已发布文档（含 markdown 正文）。
// 正文从 published_version 快照读取，原因同 GetPublishedPublicBySlug。
func (r *Repository) GetPublishedPrivateBySlug(userID int64, slug string) (*Draft, error) {
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
			 WHERE d.kind = 'post' AND d.user_id = $1 AND d.slug = $2 AND d.visibility = $3 AND d.status = $4`,
			userID, slug, VisibilityPrivate, StatusPublished,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if err := r.applyPublishedSnapshot(d); err != nil {
		return nil, err
	}
	return d, nil
}

// DraftIsPublicPublished 判断草稿是否公开已发布（用于匿名读取其图片资产）。
func (r *Repository) DraftIsPublicPublished(draftID int64) (bool, error) {
	var exists bool
	err := r.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM blog_drafts WHERE id = $1 AND kind = 'post' AND visibility = $2 AND status = $3)`,
		draftID, VisibilityPublic, StatusPublished,
	).Scan(&exists)
	return exists, err
}

// ==================== 日报 / 周报查询（仅 admin） ====================

// ListReports 返回日报/周报列表（含正文），按 report_date 倒序。
// 已发布的条目正文取自 published_version 快照，避免未发布草稿修改泄露到阅读页。
func (r *Repository) ListReports(kindFilter, fromDate, toDate string, includeDrafts bool) ([]Draft, error) {
	conds := []string{}
	args := []any{}
	switch kindFilter {
	case KindDaily, KindWeekly:
		args = append(args, kindFilter)
		conds = append(conds, fmt.Sprintf("d.kind = $%d", len(args)))
	default:
		conds = append(conds, "d.kind IN ('daily', 'weekly')")
	}
	if !includeDrafts {
		args = append(args, StatusPublished)
		conds = append(conds, fmt.Sprintf("d.status = $%d", len(args)))
	}
	if fromDate != "" {
		args = append(args, fromDate)
		conds = append(conds, fmt.Sprintf("d.report_date >= $%d::date", len(args)))
	}
	if toDate != "" {
		args = append(args, toDate)
		conds = append(conds, fmt.Sprintf("d.report_date <= $%d::date", len(args)))
	}
	rows, err := r.db.Query(
		`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE `+strings.Join(conds, " AND ")+`
		 ORDER BY d.report_date DESC NULLS LAST, d.kind DESC, d.id DESC`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Draft{}
	for rows.Next() {
		d, err := scanDraft(rows.Scan)
		if err != nil {
			return nil, err
		}
		if d.Status == StatusPublished {
			if err := r.applyPublishedSnapshot(d); err != nil {
				return nil, err
			}
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// GetReportWeek 返回指定周（weekStart ~ weekEnd）的周报与所有日报（按日期正序）。
func (r *Repository) GetReportWeek(weekStart, weekEnd string, includeDrafts bool) (*ReportWeekResponse, error) {
	statusCond := "d.status = 'published'"
	if includeDrafts {
		statusCond = "1=1"
	}
	rows, err := r.db.Query(
		`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id
		 WHERE `+statusCond+` AND (
		   (d.kind = 'weekly' AND d.report_date = $1::date) OR
		   (d.kind = 'daily' AND d.report_date >= $1::date AND d.report_date <= $2::date)
		 )
		 ORDER BY d.kind DESC, d.report_date ASC, d.id ASC`,
		weekStart, weekEnd,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resp := &ReportWeekResponse{
		WeekStart: weekStart,
		WeekEnd:   weekEnd,
		Dailies:   []Draft{},
	}
	for rows.Next() {
		d, err := scanDraft(rows.Scan)
		if err != nil {
			return nil, err
		}
		if d.Status == StatusPublished {
			if err := r.applyPublishedSnapshot(d); err != nil {
				return nil, err
			}
		}
		if d.Kind == KindWeekly && resp.Weekly == nil {
			copyD := *d
			resp.Weekly = &copyD
		} else if d.Kind == KindDaily {
			resp.Dailies = append(resp.Dailies, *d)
		}
	}
	return resp, rows.Err()
}

// GetReportBySlug 按 slug 取单篇日报/周报（含正文）。
func (r *Repository) GetReportBySlug(slug string, includeDraft bool) (*Draft, error) {
	where := `d.slug = $1 AND d.kind IN ('daily', 'weekly')`
	args := []any{slug}
	if !includeDraft {
		where += ` AND d.status = $2`
		args = append(args, StatusPublished)
	}
	d, err := scanDraft(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+draftCols+` FROM blog_drafts d LEFT JOIN blog_projects p ON p.id = d.project_id WHERE `+where,
			args...,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	if d.Status == StatusPublished {
		if err := r.applyPublishedSnapshot(d); err != nil {
			return nil, err
		}
	}
	return d, nil
}

// ImportDraft 幂等导入：ON CONFLICT (slug) DO UPDATE。visibility 固定 public。
// published=true → status=published、published_version=version、published_at 用给定时间或 NOW()。
// 用于 import-blog CLI 把存量 Markdown 迁移入库。
func (r *Repository) ImportDraft(userID int64, d Draft, publishedAt *time.Time, published bool) (*Draft, error) {
	if !ValidSlug(d.Slug) {
		return nil, fmt.Errorf("invalid slug")
	}
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	status := StatusDraft
	var pubVersion *int64
	if published {
		status = StatusPublished
		v := d.Version
		if v == 0 {
			v = 1
		}
		pubVersion = &v
	}
	out, err := r.scanDraftRet(func(dst ...any) error {
		return r.db.QueryRow(
			`INSERT INTO blog_drafts (user_id, slug, title, description, tags, cover, markdown, status, visibility, version, published_version, published_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,COALESCE($12, NOW()))
			 ON CONFLICT (slug) DO UPDATE SET
			   title = EXCLUDED.title,
			   description = EXCLUDED.description,
			   tags = EXCLUDED.tags,
			   cover = EXCLUDED.cover,
			   markdown = EXCLUDED.markdown,
			   status = EXCLUDED.status,
			   visibility = EXCLUDED.visibility,
			   version = GREATEST(blog_drafts.version+1, EXCLUDED.version),
               published_version = CASE WHEN EXCLUDED.published_version IS NOT NULL
                 THEN GREATEST(blog_drafts.version+1, EXCLUDED.version) END,
			   published_at = COALESCE(blog_drafts.published_at, EXCLUDED.published_at),
			   updated_at = NOW()
			 RETURNING `+draftRetCols,
			userID, d.Slug, d.Title, d.Description, pq.Array(tags), d.Cover, d.Markdown,
			status, VisibilityPublic, max(d.Version, 1), pubVersion, publishedAt,
		).Scan(dst...)
	})
	if err != nil {
		return nil, err
	}
	// 导入后保存一个检查点，便于事后回滚。
	_ = r.insertCheckpoint(out)
	_ = r.EnsureTags(userID, out.Tags)
	return out, nil
}

// ==================== DraftVersion ====================

const versionCols = "id, draft_id, version, title, description, tags, cover, markdown, created_at"

func (r *Repository) ListVersions(draftID int64) ([]DraftVersion, error) {
	rows, err := r.db.Query(
		`SELECT `+versionCols+` FROM blog_draft_versions WHERE draft_id = $1 ORDER BY version DESC LIMIT 100`,
		draftID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DraftVersion{}
	for rows.Next() {
		var v DraftVersion
		if err := rows.Scan(&v.ID, &v.DraftID, &v.Version, &v.Title, &v.Description, pq.Array(&v.Tags),
			&v.Cover, &v.Markdown, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetVersion 取指定版本快照（供恢复使用）。
func (r *Repository) GetVersion(draftID, version int64) (*DraftVersion, error) {
	var v DraftVersion
	err := r.db.QueryRow(
		`SELECT `+versionCols+` FROM blog_draft_versions WHERE draft_id = $1 AND version = $2`,
		draftID, version,
	).Scan(&v.ID, &v.DraftID, &v.Version, &v.Title, &v.Description, pq.Array(&v.Tags), &v.Cover, &v.Markdown, &v.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	return &v, nil
}

// applyPublishedSnapshot 用 published_version 对应的版本快照覆盖正文相关字段。
// 防止已发布草稿被编辑自动保存后，公开/私有读取直接命中草稿行的新 markdown。
// published_version 为 nil 或快照缺失时保持原值不变（向后兼容旧数据）。
func (r *Repository) applyPublishedSnapshot(d *Draft) error {
	if d == nil || d.PublishedVersion == nil {
		return nil
	}
	v, err := r.GetVersion(d.ID, *d.PublishedVersion)
	if err != nil {
		if errors.Is(err, ErrDraftNotFound) {
			return nil
		}
		return err
	}
	d.Title = v.Title
	d.Description = v.Description
	d.Tags = v.Tags
	d.Cover = v.Cover
	d.Markdown = v.Markdown
	return nil
}

// RestoreVersion 把指定版本内容写回草稿为新版本（乐观推进，不含 baseVersion 冲突，
// 因为恢复是显式动作而非自动保存）。
func (r *Repository) RestoreVersion(userID, draftID, version int64) (*Draft, error) {
	v, err := r.GetVersion(draftID, version)
	if err != nil {
		return nil, err
	}
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	// 恢复只是把历史内容写回草稿为新版本；不改变 status（线上文章仍存在，
	// 下次发布才更新线上）。若草稿当前为 published，恢复后内容与线上不一致是预期。
	d, err := r.scanDraftRet(func(dst ...any) error {
		return tx.QueryRow(
			`UPDATE blog_drafts
			   SET title = $1, description = $2, tags = $3, cover = $4, markdown = $5,
			       version = version + 1, updated_at = NOW()
			 WHERE id = $6 AND user_id = $7
			 RETURNING `+draftRetCols,
			v.Title, v.Description, pq.Array(v.Tags), v.Cover, v.Markdown, draftID, userID,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrDraftNotFound
		}
		return nil, err
	}
	// 恢复也产生一个新版本快照
	if _, err := tx.Exec(
		`INSERT INTO blog_draft_versions (draft_id, version, title, description, tags, cover, markdown)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		d.ID, d.Version, d.Title, d.Description, pq.Array(d.Tags), d.Cover, d.Markdown,
	); err != nil {
		return nil, err
	}
	if err := trimVersions(tx, d.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	_ = r.EnsureTags(userID, d.Tags)
	return d, nil
}

// trimVersionsTx 与 trimVersions 同语义，但用 *sql.DB（供非事务场景备用）。
func trimVersionsTx(db *sql.DB, draftID int64) error {
	_, err := db.Exec(
		`DELETE FROM blog_draft_versions WHERE draft_id = $1 AND version IS DISTINCT FROM (SELECT published_version FROM blog_drafts WHERE id=$1) AND id NOT IN (
			SELECT id FROM blog_draft_versions WHERE draft_id = $1 ORDER BY version DESC LIMIT 10)`,
		draftID,
	)
	return err
}

// ==================== Asset ====================

const assetCols = "id, user_id, draft_id, sha256, filename, mime, size, staging_path, created_at"

func scanAsset(sc func(...any) error) (*Asset, error) {
	a := &Asset{}
	err := sc(&a.ID, &a.UserID, &a.DraftID, &a.SHA256, &a.Filename, &a.MIME, &a.Size,
		&a.StagingPath, &a.CreatedAt)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *Repository) CreateAsset(a Asset) (*Asset, error) {
	out, err := scanAsset(func(dst ...any) error {
		return r.db.QueryRow(
			`INSERT INTO blog_assets (user_id, draft_id, sha256, filename, mime, size, staging_path)
			 VALUES ($1,$2,$3,$4,$5,$6,$7)
			 RETURNING `+assetCols,
			a.UserID, a.DraftID, a.SHA256, a.Filename, a.MIME, a.Size, a.StagingPath,
		).Scan(dst...)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// FindUserAssetBySHA 按 (user_id, sha256) 查已有资源，供上传去重。
func (r *Repository) FindUserAssetBySHA(userID int64, sha string) (*Asset, error) {
	a, err := scanAsset(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+assetCols+` FROM blog_assets WHERE user_id = $1 AND sha256 = $2 ORDER BY id LIMIT 1`,
			userID, sha,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAssetNotFound
		}
		return nil, err
	}
	return a, nil
}

// FindMediaBySHA 供公开 /media/:sha256 读取：只取 MIME 与落盘路径（走 idx_blog_assets_sha）。
func (r *Repository) FindMediaBySHA(sha string) (mime, path string, err error) {
	err = r.db.QueryRow(
		`SELECT mime, staging_path FROM blog_assets WHERE sha256 = $1 LIMIT 1`, sha,
	).Scan(&mime, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrAssetNotFound
	}
	return mime, path, err
}

// ==================== CLI Token ====================

const cliTokenCols = "id, user_id, name, token_hint, last_used_at, last_used_ip, created_at"

func scanCliToken(sc func(...any) error) (*CliToken, error) {
	t := &CliToken{}
	if err := sc(&t.ID, &t.UserID, &t.Name, &t.TokenHint, &t.LastUsedAt, &t.LastUsedIP, &t.CreatedAt); err != nil {
		return nil, err
	}
	return t, nil
}

// CreateCliToken 写入令牌哈希与展示用 hint。同账号未吊销同名 → ErrCliTokenNameExists。
func (r *Repository) CreateCliToken(userID int64, name, tokenHash, tokenHint string) (*CliToken, error) {
	t, err := scanCliToken(func(dst ...any) error {
		return r.db.QueryRow(
			`INSERT INTO blog_cli_tokens (user_id, name, token_hash, token_hint)
			 VALUES ($1,$2,$3,$4)
			 RETURNING `+cliTokenCols,
			userID, name, tokenHash, tokenHint,
		).Scan(dst...)
	})
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrCliTokenNameExists
		}
		return nil, err
	}
	return t, nil
}

// ListCliTokens 列出本人未吊销的令牌，新建的在前。
func (r *Repository) ListCliTokens(userID int64) ([]CliToken, error) {
	rows, err := r.db.Query(
		`SELECT `+cliTokenCols+` FROM blog_cli_tokens
		 WHERE user_id = $1 AND revoked_at IS NULL
		 ORDER BY created_at DESC, id DESC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CliToken{}
	for rows.Next() {
		t, err := scanCliToken(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// FindActiveCliTokenByHash 按哈希查未吊销令牌，供鉴权中间件使用。
func (r *Repository) FindActiveCliTokenByHash(tokenHash string) (*CliToken, error) {
	t, err := scanCliToken(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+cliTokenCols+` FROM blog_cli_tokens WHERE token_hash = $1 AND revoked_at IS NULL`,
			tokenHash,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCliTokenNotFound
		}
		return nil, err
	}
	return t, nil
}

// GetActiveCliToken 按 id 查本人未吊销令牌（whoami 取设备名）。
func (r *Repository) GetActiveCliToken(userID, id int64) (*CliToken, error) {
	t, err := scanCliToken(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+cliTokenCols+` FROM blog_cli_tokens WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`,
			id, userID,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCliTokenNotFound
		}
		return nil, err
	}
	return t, nil
}

// RevokeCliToken 吊销本人未吊销的令牌，返回被吊销的令牌（审计取设备名）。
// 不存在、非本人或已吊销 → ErrCliTokenNotFound。
func (r *Repository) RevokeCliToken(userID, id int64) (*CliToken, error) {
	t, err := scanCliToken(func(dst ...any) error {
		return r.db.QueryRow(
			`UPDATE blog_cli_tokens SET revoked_at = NOW()
			 WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL
			 RETURNING `+cliTokenCols,
			id, userID,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCliTokenNotFound
		}
		return nil, err
	}
	return t, nil
}

// TouchCliToken 节流更新使用记录：一分钟内多次请求只写一次。
func (r *Repository) TouchCliToken(id int64, ip string) error {
	_, err := r.db.Exec(
		`UPDATE blog_cli_tokens SET last_used_at = NOW(), last_used_ip = $2
		 WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < NOW() - INTERVAL '1 minute')`,
		id, ip,
	)
	return err
}

// ==================== Project ====================

const projectCols = "id, user_id, name, intro, sort_order, created_at, updated_at"

func scanProject(sc func(...any) error) (*Project, error) {
	p := &Project{}
	err := sc(&p.ID, &p.UserID, &p.Name, &p.Intro, &p.SortOrder, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func (r *Repository) ListProjects(userID int64) ([]Project, error) {
	rows, err := r.db.Query(
		`SELECT `+projectCols+` FROM blog_projects WHERE user_id = $1 ORDER BY sort_order ASC, id ASC`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// ListPublicProjectsWithCount 列出所有 project 及公开已发布文章数（无需鉴权）。
func (r *Repository) ListPublicProjectsWithCount() ([]ProjectPublic, error) {
	rows, err := r.db.Query(
		`SELECT p.id, p.name, p.intro, COUNT(d.id)
		 FROM blog_projects p
		 LEFT JOIN blog_drafts d ON d.project_id = p.id AND d.kind = 'post' AND d.visibility = 'public' AND d.status = 'published'
		 GROUP BY p.id, p.name, p.intro, p.sort_order
		 HAVING COUNT(d.id) > 0
		 ORDER BY p.sort_order ASC, p.id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectPublic{}
	for rows.Next() {
		var pp ProjectPublic
		if err := rows.Scan(&pp.ID, &pp.Name, &pp.Intro, &pp.PostCount); err != nil {
			return nil, err
		}
		out = append(out, pp)
	}
	return out, rows.Err()
}

// ListAllProjectsWithCount 列出所有 project 及已发布文章数（公开+私有，不限 visibility）。
// 供 admin 预览页 /blog/preview/projects 使用；路由层 adminOnlyGuard 已挡普通 blog 用户。
func (r *Repository) ListAllProjectsWithCount() ([]ProjectPublic, error) {
	rows, err := r.db.Query(
		`SELECT p.id, p.name, p.intro, COUNT(d.id)
		 FROM blog_projects p
		 LEFT JOIN blog_drafts d ON d.project_id = p.id AND d.kind = 'post' AND d.status = 'published'
		 GROUP BY p.id, p.name, p.intro, p.sort_order
		 ORDER BY p.sort_order ASC, p.id ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectPublic{}
	for rows.Next() {
		var pp ProjectPublic
		if err := rows.Scan(&pp.ID, &pp.Name, &pp.Intro, &pp.PostCount); err != nil {
			return nil, err
		}
		out = append(out, pp)
	}
	return out, rows.Err()
}

func (r *Repository) CreateProject(userID int64, p Project) (*Project, error) {
	out, err := scanProject(func(dst ...any) error {
		return r.db.QueryRow(
			`INSERT INTO blog_projects (user_id, name, intro)
			 VALUES ($1,$2,$3)
			 RETURNING `+projectCols,
			userID, p.Name, p.Intro,
		).Scan(dst...)
	})
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrConflict
		}
		return nil, err
	}
	return out, nil
}

func (r *Repository) GetProject(userID, id int64) (*Project, error) {
	p, err := scanProject(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+projectCols+` FROM blog_projects WHERE id = $1 AND user_id = $2`,
			id, userID,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, err
	}
	return p, nil
}

// GetProjectByID 不带 user 过滤，供公开读（/projects/:id）与 admin 预览使用。
// project 元数据本身不敏感，属主校验在写操作端（Update/Delete）已单独做。
func (r *Repository) GetProjectByID(id int64) (*Project, error) {
	p, err := scanProject(func(dst ...any) error {
		return r.db.QueryRow(
			`SELECT `+projectCols+` FROM blog_projects WHERE id = $1`,
			id,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		return nil, err
	}
	return p, nil
}

func (r *Repository) UpdateProject(userID, id int64, req UpdateProjectRequest) (*Project, error) {
	sets := []string{"updated_at = NOW()"}
	args := []any{}
	n := 1
	add := func(col, expr string, val any) {
		sets = append(sets, fmt.Sprintf("%s = $%d", col, n))
		args = append(args, val)
		n++
	}
	if req.Name != nil {
		add("name", "", *req.Name)
	}
	if req.Intro != nil {
		add("intro", "", *req.Intro)
	}
	if req.SortOrder != nil {
		add("sort_order", "", *req.SortOrder)
	}
	args = append(args, id, userID)
	p, err := scanProject(func(dst ...any) error {
		return r.db.QueryRow(
			fmt.Sprintf(
				`UPDATE blog_projects SET %s WHERE id = $%d AND user_id = $%d RETURNING `+projectCols,
				strings.Join(sets, ", "), n, n+1,
			),
			args...,
		).Scan(dst...)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrProjectNotFound
		}
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" {
			return nil, ErrConflict
		}
		return nil, err
	}
	return p, nil
}

func (r *Repository) DeleteProject(userID, id int64) error {
	res, err := r.db.Exec(`DELETE FROM blog_projects WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrProjectNotFound
	}
	return nil
}

func (r *Repository) ReorderProjects(userID int64, items []ReorderItem) error {
	tx, err := r.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, item := range items {
		if _, err := tx.Exec(
			`UPDATE blog_projects SET sort_order = $1, updated_at = NOW() WHERE id = $2 AND user_id = $3`,
			item.SortOrder, item.ID, userID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SetDraftProject 切换文章归属（不含版本变更，不触发"未发布修改"）。
func (r *Repository) SetDraftProject(userID, id int64, projectID *int64) error {
	res, err := r.db.Exec(
		`UPDATE blog_drafts SET project_id = $1 WHERE id = $2 AND user_id = $3`,
		projectID, id, userID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrDraftNotFound
	}
	return nil
}

// ==================== AuditLog ====================

func (r *Repository) InsertAudit(userID *int64, action, detail string) error {
	_, err := r.db.Exec(
		`INSERT INTO blog_audit_logs (user_id, action, detail) VALUES ($1,$2,$3)`,
		userID, action, detail,
	)
	return err
}
