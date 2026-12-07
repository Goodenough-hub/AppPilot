package blog

import "time"

// Draft 状态机：
//
//	draft      —— 草稿/已撤回（线上不可见）
//	published  —— 发布成功（线上可见，published_commit_sha 已记录）
//	publishing —— 发布 job 进行中（queued→building 期间）
//	unpublishing —— 撤回 job 进行中
//
// 失败的发布/撤回不改变线上旧版本，状态回退到上一个稳定态。
const (
	StatusDraft        = "draft"
	StatusPublished    = "published"
	StatusPublishing   = "publishing"
	StatusUnpublishing = "unpublishing"
)

// 可见性：public 公开（任何人可读），private 仅作者可读。
const (
	VisibilityPublic  = "public"
	VisibilityPrivate = "private"
)

// 文档类型：post 普通博客文章，daily 日报，weekly 周报。
// daily/weekly 强制 private，仅管理员可见，不进公开博客列表/RSS/搜索。
const (
	KindPost   = "post"
	KindDaily  = "daily"
	KindWeekly = "weekly"
)

// BlogUser 是 FluxBlog 独立账号，与 finflow/admin 的 users 表隔离。
// 软删除用 deleted_at；停用/删除时递增 token_version 使现有令牌立即失效。
type BlogUser struct {
	ID           int64      `json:"id"`
	Username     string     `json:"username"`
	PasswordHash string     `json:"-"`
	IsEnabled    bool       `json:"isEnabled"`
	TokenVersion int64      `json:"tokenVersion"`
	DeletedAt    *time.Time `json:"deletedAt,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
}

type Draft struct {
	ID                    int64      `json:"id"`
	UserID                int64      `json:"userId"`
	Slug                  string     `json:"slug"`
	Title                 string     `json:"title"`
	Description           string     `json:"description"`
	Tags                  []string   `json:"tags"`
	Cover                 *string    `json:"cover"`
	Markdown              string     `json:"markdown"`
	Status                string     `json:"status"`
	Visibility            string     `json:"visibility"`
	Kind                  string     `json:"kind"`
	ReportDate            *string    `json:"reportDate,omitempty"`
	Version               int64      `json:"version"`
	PublishedCommitSha    *string    `json:"publishedCommitSha,omitempty"`
	PublishedVersion      *int64     `json:"publishedVersion,omitempty"`
	HasUnpublishedChanges bool       `json:"hasUnpublishedChanges"`
	ProjectID             *int64     `json:"projectId,omitempty"`
	ProjectName           *string    `json:"projectName,omitempty"`
	PublishedAt           *time.Time `json:"publishedAt,omitempty"`
	ScheduledPublishAt    *time.Time `json:"scheduledPublishAt,omitempty"`
	CreatedAt             time.Time  `json:"createdAt"`
	UpdatedAt             time.Time  `json:"updatedAt"`
}

type DraftVersion struct {
	ID          int64     `json:"id"`
	DraftID     int64     `json:"draftId"`
	Version     int64     `json:"version"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Tags        []string  `json:"tags"`
	Cover       *string   `json:"cover"`
	Markdown    string    `json:"markdown"`
	CreatedAt   time.Time `json:"createdAt"`
}

type Asset struct {
	ID          int64     `json:"id"`
	UserID      int64     `json:"userId"`
	DraftID     *int64    `json:"draftId,omitempty"`
	SHA256      string    `json:"sha256"`
	Filename    string    `json:"filename"`
	MIME        string    `json:"mime"`
	Size        int64     `json:"size"`
	StagingPath string    `json:"-"` // 服务端路径，不外泄
	CreatedAt   time.Time `json:"createdAt"`
}

type AuditLog struct {
	ID        int64     `json:"id"`
	UserID    *int64    `json:"userId,omitempty"`
	Action    string    `json:"action"`
	Detail    string    `json:"detail"`
	CreatedAt time.Time `json:"createdAt"`
}

// CliToken 是 CLI 个人令牌（PAT）的列表视图。库里只存哈希，明文不在此结构中。
// ID 以十进制字符串输出，与 encodeID 一致。
type CliToken struct {
	ID         int64      `json:"id,string"`
	UserID     int64      `json:"-"`
	Name       string     `json:"name"`
	TokenHint  string     `json:"tokenHint"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	LastUsedIP *string    `json:"lastUsedIp"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// CreateCliTokenRequest 新建令牌：name 为设备名，1–64 字符（按 rune 计）。
type CreateCliTokenRequest struct {
	Name string `json:"name"`
}

// Project 是文章的归属分类，一篇文章只属于一个 project（可空）。
type Project struct {
	ID        int64     `json:"id"`
	UserID    int64     `json:"userId"`
	Name      string    `json:"name"`
	Intro     string    `json:"intro"`
	SortOrder int       `json:"sortOrder"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ProjectPublic 是公开读场景的 project 简视图（含公开文章数）。
type ProjectPublic struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Intro     string `json:"intro"`
	PostCount int    `json:"postCount"`
}

// ---- 请求体 ----

type LoginRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

type CreateDraftRequest struct {
	Slug        string   `json:"slug" binding:"required"`
	Title       string   `json:"title" binding:"required"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Cover       *string  `json:"cover"`
	Markdown    string   `json:"markdown"`
	Visibility  *string  `json:"visibility"`
	Kind        *string  `json:"kind"`
	ReportDate  *string  `json:"reportDate"`
	ProjectID   *int64   `json:"projectId"`
}

// UpdateDraftRequest 必须提交 BaseVersion 做乐观锁；冲突返回 409。
type UpdateDraftRequest struct {
	Slug        *string  `json:"slug"`
	Title       *string  `json:"title"`
	Description *string  `json:"description"`
	Tags        []string `json:"tags"`
	Cover       *string  `json:"cover"`
	Markdown    *string  `json:"markdown"`
	Visibility  *string  `json:"visibility"`
	Kind        *string  `json:"kind"`
	ReportDate  *string  `json:"reportDate"`
	ProjectID   *int64   `json:"projectId"`
	BaseVersion int64    `json:"baseVersion" binding:"required"`
}

// PublishRequest 可携带发布时的可见性、发布时间、定时发布时间、项目归属、标签。
// 缺省字段保持原值；ScheduledPublishAt 非 nil 表示定时发布（status 保持 draft）。
type PublishRequest struct {
	Visibility         *string    `json:"visibility"`
	PublishedAt        *time.Time `json:"publishedAt"`
	SyncCreatedAt      bool       `json:"syncCreatedAt"`
	ScheduledPublishAt *time.Time `json:"scheduledPublishAt"`
	ProjectID          *int64     `json:"projectId"`
	Tags               []string   `json:"tags"`
}

type UpdatePublishedAtRequest struct {
	PublishedAt   *time.Time `json:"publishedAt" binding:"required"`
	SyncCreatedAt bool       `json:"syncCreatedAt"`
}

// ---- Project 请求体 ----

type CreateProjectRequest struct {
	Name  string `json:"name" binding:"required"`
	Intro string `json:"intro"`
}

type UpdateProjectRequest struct {
	Name      *string `json:"name"`
	Intro     *string `json:"intro"`
	SortOrder *int    `json:"sortOrder"`
}

type CreateTagRequest struct {
	Name string `json:"name" binding:"required"`
}

type RenameTagRequest struct {
	OldName string `json:"oldName" binding:"required"`
	NewName string `json:"newName" binding:"required"`
}

type ReorderItem struct {
	ID        int64 `json:"id"`
	SortOrder int   `json:"sortOrder"`
}

type ReorderProjectsRequest struct {
	Items []ReorderItem `json:"items" binding:"required"`
}

type SetDraftProjectRequest struct {
	ProjectID *int64 `json:"projectId"`
}

// DraftSummary 是列表场景的精简视图：不含 markdown 正文。
type DraftSummary struct {
	ID                 int64      `json:"id"`
	Slug               string     `json:"slug"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	Tags               []string   `json:"tags"`
	Cover              *string    `json:"cover,omitempty"`
	Status             string     `json:"status"`
	Visibility         string     `json:"visibility"`
	Kind               string     `json:"kind"`
	ReportDate         *string    `json:"reportDate,omitempty"`
	Version            int64      `json:"version"`
	ProjectID          *int64     `json:"projectId,omitempty"`
	ProjectName        *string    `json:"projectName,omitempty"`
	PublishedAt        *time.Time `json:"publishedAt,omitempty"`
	ScheduledPublishAt *time.Time `json:"scheduledPublishAt,omitempty"`
	UpdatedAt          time.Time  `json:"updatedAt"`
}

// ---- Admin 管理 blog 账号的请求体 ----

type CreateBlogUserRequest struct {
	Username string `json:"username" binding:"required,min=3,max=64"`
	Password string `json:"password" binding:"required,min=6"`
}

type UpdateBlogUserRequest struct {
	Username  *string `json:"username"`
	IsEnabled *bool   `json:"isEnabled"`
}

type ResetPasswordRequest struct {
	Password string `json:"password" binding:"required,min=6"`
}

// ReportWeekResponse 周视图聚合响应：含该周（周一~周日）的周报与所有日报。
type ReportWeekResponse struct {
	WeekStart string  `json:"weekStart"`
	WeekEnd   string  `json:"weekEnd"`
	Weekly    *Draft  `json:"weekly"`
	Dailies   []Draft `json:"dailies"`
}
