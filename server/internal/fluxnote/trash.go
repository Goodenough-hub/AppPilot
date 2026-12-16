package fluxnote

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"golang.org/x/text/unicode/norm"
)

// A tombstone keeps the item and its path, so a delete can be undone until collect
// reclaims the content. Trash lists exactly the deletions that are still restorable.
type deleted struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Deleted int64  `json:"deleted"`
	Bytes   int64  `json:"bytes"`
}

func (s server) trash(c *gin.Context) {
	r, e := s.db.Query(`
SELECT i.item,v.path,extract(epoch from v.created_at)::bigint,
       COALESCE((SELECT octet_length(b.body) FROM fluxnote_versions h
                 JOIN fluxnote_blobs b USING(owner,hash)
                 WHERE h.owner=i.owner AND h.item=i.item AND h.hash IS NOT NULL
                 ORDER BY h.seq DESC LIMIT 1),0)
FROM fluxnote_items i JOIN fluxnote_versions v ON v.seq=i.seq
WHERE i.owner=$1 AND i.active_path IS NULL
ORDER BY v.seq DESC`, auth(c).owner)
	if e != nil {
		c.Status(500)
		return
	}
	defer r.Close()
	out := []deleted{}
	for r.Next() {
		var d deleted
		if r.Scan(&d.ID, &d.Path, &d.Deleted, &d.Bytes) != nil {
			c.Status(500)
			return
		}
		out = append(out, d)
	}
	if r.Err() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, out)
}

// restore republishes the newest content of a deleted item as a new revision, so other
// devices see an ordinary change instead of a resurrection they cannot merge.
func (s server) restore(c *gin.Context) {
	id := c.Param("id")
	if !uuid.MatchString(id) {
		c.Status(400)
		return
	}
	a := auth(c)
	tx, e := s.db.BeginTx(c.Request.Context(), nil)
	if e != nil {
		c.Status(500)
		return
	}
	defer tx.Rollback()
	var owner int64
	if e = tx.QueryRow("SELECT id FROM blog_users WHERE id=$1 FOR UPDATE", a.owner).Scan(&owner); e != nil {
		c.Status(500)
		return
	}
	var live sql.NullString
	e = tx.QueryRow("SELECT active_path FROM fluxnote_items WHERE owner=$1 AND item=$2", a.owner, id).Scan(&live)
	if errors.Is(e, sql.ErrNoRows) {
		c.Status(http.StatusNotFound)
		return
	}
	if e != nil {
		c.Status(500)
		return
	}
	if live.Valid {
		c.Status(http.StatusConflict)
		return
	}
	var path, hash string
	e = tx.QueryRow(`SELECT path,hash FROM fluxnote_versions
 WHERE owner=$1 AND item=$2 AND hash IS NOT NULL ORDER BY seq DESC LIMIT 1`, a.owner, id).Scan(&path, &hash)
	if errors.Is(e, sql.ErrNoRows) {
		// collect already reclaimed the content, so nothing is left to restore
		c.Status(http.StatusGone)
		return
	}
	if e != nil {
		c.Status(500)
		return
	}
	key := strings.ToLower(norm.NFC.String(path))
	var taken bool
	if e = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM fluxnote_items WHERE owner=$1 AND active_path=$2 AND item<>$3)",
		a.owner, key, id).Scan(&taken); e != nil {
		c.Status(500)
		return
	}
	if taken {
		c.JSON(409, gin.H{"error": "path_taken"})
		return
	}
	var seq int64
	e = tx.QueryRow(`INSERT INTO fluxnote_versions(owner,device,item,path,hash) VALUES($1,$2,$3,$4,$5) RETURNING seq`,
		a.owner, a.device, id, path, hash).Scan(&seq)
	if e == nil {
		_, e = tx.Exec(`INSERT INTO fluxnote_items(owner,item,seq,active_path) VALUES($1,$2,$3,$4)
 ON CONFLICT(owner,item) DO UPDATE SET seq=excluded.seq,active_path=excluded.active_path`,
			a.owner, id, seq, key)
	}
	if e != nil || tx.Commit() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, gin.H{"seq": seq})
}
