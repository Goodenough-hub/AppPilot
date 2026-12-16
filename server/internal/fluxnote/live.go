package fluxnote

import (
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/websocket"
)

// Native clients present a device bearer before the upgrade. Send no names,
// content or IDs. Include Studio edits which do not create file revisions.
func (s server) live(c *gin.Context) {
	a := auth(c)
	if !strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
		c.Status(400)
		return
	}
	ws := websocket.Server{Handler: func(conn *websocket.Conn) {
		defer conn.Close()
		conn.MaxPayloadBytes = 1024
		done := make(chan struct{})
		go func() { defer close(done); var ignored string; _ = websocket.Message.Receive(conn, &ignored) }()
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		var last string
		sent := time.Time{}
		for {
			var stamp string
			err := s.db.QueryRowContext(c.Request.Context(), `
   SELECT concat_ws(':',(SELECT max(seq) FROM fluxnote_versions WHERE owner=d.owner),
    (SELECT concat(count(*),'-',sum(version),'-',max(updated_at)) FROM blog_drafts WHERE user_id=d.owner))
    FROM fluxnote_devices d JOIN blog_users u ON u.id=d.owner
    WHERE d.id=$1 AND d.owner=$2 AND d.revoked_at IS NULL AND u.token_version=d.epoch AND u.is_enabled AND u.deleted_at IS NULL`, a.device, a.owner).Scan(&stamp)
			if err != nil {
				return
			}
			if stamp != last || time.Since(sent) > 25*time.Second {
				event := "ping"
				if stamp != last {
					event = "changed"
				}
				conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if websocket.Message.Send(conn, event) != nil {
					return
				}
				sent = time.Now()
				last = stamp
			}
			select {
			case <-done:
				return
			case <-c.Request.Context().Done():
				return
			case <-ticker.C:
			}
		}
	}}
	ws.ServeHTTP(c.Writer, c.Request)
}

func (s server) rename(c *gin.Context) {
	var in struct{ Name string }
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || c.ShouldBindJSON(&in) != nil || len(in.Name) > 128 || strings.TrimSpace(in.Name) == "" {
		c.Status(400)
		return
	}
	result, err := s.db.Exec("UPDATE fluxnote_devices SET name=$1 WHERE id=$2 AND owner=$3 AND revoked_at IS NULL", strings.TrimSpace(in.Name), id, auth(c).owner)
	if err != nil {
		c.Status(500)
		return
	}
	if n, _ := result.RowsAffected(); n != 1 {
		c.Status(404)
		return
	}
	c.Status(204)
}
