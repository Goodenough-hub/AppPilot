package fluxnote

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"apppilot-server/internal/blog"
	"github.com/gin-gonic/gin"
)

// Same administrator check as Studio. A replica can only edit its owner's
// existing Markdown. It cannot publish, change visibility or edit metadata.
func (s server) editor(c *gin.Context) {
	var username string
	if s.admin == nil || s.db.QueryRow("SELECT username FROM blog_users WHERE id=$1", auth(c).owner).Scan(&username) != nil {
		c.AbortWithStatus(403)
		return
	}
	if _, _, e := s.admin.FindAdminCredentials(username); e != nil {
		c.AbortWithStatus(403)
	}
}
func (s server) drafts(c *gin.Context) {
	rows, e := blog.NewRepository(s.db).ListDrafts(auth(c).owner)
	if e != nil {
		c.Status(500)
		return
	}
	c.JSON(200, rows)
}
func (s server) edit(c *gin.Context) {
	id, e := strconv.ParseInt(c.Param("id"), 10, 64)
	var req struct {
		Markdown    *string
		BaseVersion int64
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<20)
	if e != nil || c.ShouldBindJSON(&req) != nil || req.Markdown == nil || strings.ContainsRune(*req.Markdown, 0) || req.BaseVersion < 1 {
		c.Status(400)
		return
	}
	version, e := updateBody(s.db, auth(c).owner, id, req.BaseVersion, *req.Markdown)
	if errors.Is(e, sql.ErrNoRows) {
		c.Status(409)
		return
	}
	if e != nil {
		c.Status(500)
		return
	}
	c.JSON(200, gin.H{"version": version})
}

// Keep the previous body recoverable. Never overwrite scheduled content or a
// published row whose immutable snapshot is missing.
func updateBody(db *sql.DB, owner, id, version int64, body string) (int64, error) {
	tx, e := db.Begin()
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	var seq int64
	e = tx.QueryRow(`SELECT version FROM blog_drafts d WHERE id=$1 AND user_id=$2 AND version=$3
 AND scheduled_publish_at IS NULL AND (status='draft' OR (status='published' AND EXISTS (
 SELECT 1 FROM blog_draft_versions v WHERE v.draft_id=d.id AND v.version=d.published_version))) FOR UPDATE`, id, owner, version).Scan(&seq)
	if e != nil {
		return 0, e
	}
	_, e = tx.Exec(`INSERT INTO blog_draft_versions(draft_id,version,title,description,tags,cover,markdown)
 SELECT id,version,title,description,tags,cover,markdown FROM blog_drafts WHERE id=$1
 ON CONFLICT(draft_id,version) DO NOTHING`, id)
	if e != nil {
		return 0, e
	}
	e = tx.QueryRow("UPDATE blog_drafts SET markdown=$1,version=version+1,updated_at=now() WHERE id=$2 RETURNING version", body, id).Scan(&seq)
	if e != nil {
		return 0, e
	}
	return seq, tx.Commit()
}
