// Package fluxnote serves private device replicas, separate from public blog assets.
package fluxnote

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"apppilot-server/internal/blog"
	"github.com/gin-gonic/gin"
	"golang.org/x/text/unicode/norm"
)

type server struct {
	db     *sql.DB
	secret string
	admin  blog.AdminUserVerifier
}
type identity struct{ owner, device int64 }
type revision struct {
	Seq    int64  `json:"seq"`
	ID     string `json:"id"`
	Path   string `json:"path"`
	Hash   string `json:"hash"` // empty denotes a tombstone
	Device int64  `json:"device"`
}

const maxBytes = 16 << 20

// Include history in the allowance. Never reclaim a user's older revisions
// automatically when an upload would exceed this limit.
const maxStoredBytes = 2 << 30

var uuid = regexp.MustCompile("^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

func Register(g *gin.RouterGroup, db *sql.DB, secret string, admin blog.AdminUserVerifier) {
	s := server{db, secret, admin}
	g.Use(func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if len(secret) < 32 {
			c.AbortWithStatus(503)
		}
	})
	g.POST("/devices", s.pair)
	g.Use(s.authenticate)
	g.GET("/devices", s.devices)
	g.PATCH("/devices/:id", s.rename)
	g.GET("/ws", s.live)
	g.DELETE("/devices/:id", s.revoke)
	g.GET("/usage", s.usage)
	g.POST("/backup", s.backup)
	g.GET("/backups", s.backups)
	g.GET("/backups/:id", s.downloadBackup)
	g.GET("/trash", s.trash)
	g.POST("/trash/:id/restore", s.restore)
	g.GET("/head", s.head)
	g.GET("/manifest", s.manifest)
	g.GET("/history/:id", s.history)
	g.GET("/versions/:seq", s.download)
	g.POST("/items", s.write)
	g.GET("/drafts", s.editor, s.drafts)
	g.PATCH("/drafts/:id", s.editor, s.edit)
}
func bearer(c *gin.Context) string {
	t, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return t
}
func digest(v string) []byte { h := sha256.Sum256([]byte(v)); return h[:] }
func (s server) pair(c *gin.Context) {
	// A CLI token or ambient Studio cookie must never enroll a device.
	claims, err := blog.ParseToken(bearer(c), s.secret)
	if err != nil {
		c.Status(401)
		return
	}
	var in struct{ Name string }
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 2048)
	if c.ShouldBindJSON(&in) != nil || strings.TrimSpace(in.Name) == "" || len(in.Name) > 128 {
		c.Status(400)
		return
	}
	var b [32]byte
	if _, err = rand.Read(b[:]); err != nil {
		c.Status(500)
		return
	}
	token := "fn1_" + base64.RawURLEncoding.EncodeToString(b[:])
	var id int64
	err = s.db.QueryRow(`INSERT INTO fluxnote_devices(owner,name,digest,epoch)
 SELECT id,$1,$2,token_version FROM blog_users WHERE id=$3 AND is_enabled AND deleted_at IS NULL AND token_version=$4 RETURNING id`, in.Name, digest(token), claims.UserID, claims.TokenVersion).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		c.Status(401)
		return
	}
	if err != nil {
		c.Status(500)
		return
	}
	c.JSON(201, gin.H{"token": token, "device": id, "owner": claims.UserID})
}
func (s server) authenticate(c *gin.Context) {
	t := bearer(c)
	var a identity
	if !strings.HasPrefix(t, "fn1_") || s.db.QueryRow(`SELECT d.owner,d.id FROM fluxnote_devices d JOIN blog_users u ON u.id=d.owner
 WHERE d.digest=$1 AND d.revoked_at IS NULL AND u.is_enabled AND u.deleted_at IS NULL AND u.token_version=d.epoch`, digest(t)).Scan(&a.owner, &a.device) != nil {
		c.AbortWithStatus(401)
		return
	}
	// Any authenticated call counts as activity; the interval keeps it to one write a minute.
	_, _ = s.db.Exec("UPDATE fluxnote_devices SET last_seen=now() WHERE id=$1 AND last_seen<now()-interval '1 minute'", a.device)
	c.Set("replica", a)
}
func auth(c *gin.Context) identity { return c.MustGet("replica").(identity) }
func (s server) devices(c *gin.Context) {
	r, e := s.db.Query("SELECT id,name,extract(epoch from last_seen)::bigint FROM fluxnote_devices WHERE owner=$1 AND revoked_at IS NULL AND epoch=(SELECT token_version FROM blog_users WHERE id=$1) ORDER BY last_seen DESC", auth(c).owner)
	if e != nil {
		c.Status(500)
		return
	}
	defer r.Close()
	out := []gin.H{}
	for r.Next() {
		var id int64
		var name string
		var seen int64
		if r.Scan(&id, &name, &seen) != nil {
			c.Status(500)
			return
		}
		out = append(out, gin.H{"id": id, "name": name, "seen": seen})
	}
	if r.Err() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, out)
}
func (s server) revoke(c *gin.Context) {
	id, e := strconv.ParseInt(c.Param("id"), 10, 64)
	if e != nil {
		c.Status(400)
		return
	}
	_, e = s.db.Exec("UPDATE fluxnote_devices SET revoked_at=now() WHERE owner=$1 AND id=$2", auth(c).owner, id)
	if e != nil {
		c.Status(500)
		return
	}
	c.Status(204)
}
func (s server) manifest(c *gin.Context) {
	after, e := strconv.ParseInt(c.DefaultQuery("after", "0"), 10, 64)
	if e != nil || after < 0 {
		c.Status(400)
		return
	}
	s.list(c, `JOIN fluxnote_items i USING(owner,item,seq) WHERE v.owner=$1 AND v.seq>$2 ORDER BY v.seq`, after)
}

// A cheap change stamp, so an idle device skips the manifest entirely.
func (s server) head(c *gin.Context) {
	var seq int64
	if s.db.QueryRow("SELECT COALESCE(max(seq),0) FROM fluxnote_versions WHERE owner=$1", auth(c).owner).Scan(&seq) != nil {
		c.Status(500)
		return
	}
	c.JSON(200, gin.H{"seq": seq})
}

// A version list needs a time and a size to be usable in a picker; the manifest keeps the
// leaner shape because it is sent on every poll.
type historyEntry struct {
	Seq     int64  `json:"seq"`
	ID      string `json:"id"`
	Path    string `json:"path"`
	Hash    string `json:"hash"`
	Device  int64  `json:"device"`
	Created int64  `json:"created"`
	Bytes   int64  `json:"bytes"`
}

func (s server) history(c *gin.Context) {
	id := c.Param("id")
	if !uuid.MatchString(id) {
		c.Status(400)
		return
	}
	r, e := s.db.Query(`SELECT v.seq,v.item,v.path,COALESCE(v.hash,''),v.device,
 extract(epoch from v.created_at)::bigint,COALESCE(octet_length(b.body),0)
 FROM fluxnote_versions v LEFT JOIN fluxnote_blobs b ON b.owner=v.owner AND b.hash=v.hash
 WHERE v.owner=$1 AND v.item=$2 ORDER BY v.seq DESC`, auth(c).owner, id)
	if e != nil {
		c.Status(500)
		return
	}
	defer r.Close()
	out := []historyEntry{}
	for r.Next() {
		var h historyEntry
		if r.Scan(&h.Seq, &h.ID, &h.Path, &h.Hash, &h.Device, &h.Created, &h.Bytes) != nil {
			c.Status(500)
			return
		}
		out = append(out, h)
	}
	if r.Err() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, out)
}

// Storage this account occupies, so the client can show it before a write fails.
func (s server) usage(c *gin.Context) {
	var used int64
	if s.db.QueryRow("SELECT COALESCE((SELECT bytes FROM fluxnote_usage WHERE owner=$1),0)", auth(c).owner).Scan(&used) != nil {
		c.Status(500)
		return
	}
	c.JSON(200, gin.H{"used": used, "limit": maxStoredBytes})
}
func (s server) list(c *gin.Context, filter string, arg any) {
	r, e := s.db.Query(`SELECT v.seq,v.item,v.path,COALESCE(v.hash,''),v.device FROM fluxnote_versions v `+filter, auth(c).owner, arg)
	if e != nil {
		c.Status(500)
		return
	}
	defer r.Close()
	out := []revision{}
	for r.Next() {
		var v revision
		if r.Scan(&v.Seq, &v.ID, &v.Path, &v.Hash, &v.Device) != nil {
			c.Status(500)
			return
		}
		out = append(out, v)
	}
	if r.Err() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, out)
}
func (s server) download(c *gin.Context) {
	seq, e := strconv.ParseInt(c.Param("seq"), 10, 64)
	if e != nil {
		c.Status(400)
		return
	}
	var b []byte
	e = s.db.QueryRow("SELECT body FROM fluxnote_versions JOIN fluxnote_blobs USING(owner,hash) WHERE owner=$1 AND seq=$2", auth(c).owner, seq).Scan(&b)
	if errors.Is(e, sql.ErrNoRows) {
		c.Status(404)
		return
	}
	if e != nil {
		c.Status(500)
		return
	}
	c.Data(200, "application/octet-stream", b)
}
func valid(p string) bool {
	if !utf8.ValidString(p) || len(p) > 1024 || path.Clean(p) != p || strings.ContainsAny(p, "\x00\\:\r\n") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part[0] == '.' || len(part) > 255 {
			return false
		}
	}
	return true
}
func (s server) write(c *gin.Context) {
	var in struct {
		ID, Path string
		Base     int64
		Body     *[]byte
		Deleted  bool
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 23<<20)
	if c.ShouldBindJSON(&in) != nil || !uuid.MatchString(in.ID) || !valid(in.Path) || in.Base < 0 || in.Deleted != (in.Body == nil) || in.Deleted && in.Base == 0 {
		c.Status(400)
		return
	}
	if in.Body != nil && len(*in.Body) > maxBytes {
		c.Status(413)
		return
	}
	a := auth(c)
	// An account at its limit would otherwise fail here for ever. Free the replayed history
	// first, in its own transaction so the cleanup survives a write that is still too large.
	if in.Body != nil {
		var usage int64
		if s.db.QueryRow("SELECT COALESCE((SELECT bytes FROM fluxnote_usage WHERE owner=$1),0)", a.owner).Scan(&usage) == nil &&
			usage+int64(len(*in.Body)) > maxStoredBytes {
			_, _ = s.collect(a.owner)
		}
	}
	tx, e := s.db.BeginTx(c.Request.Context(), nil)
	if e != nil {
		c.Status(500)
		return
	}
	defer tx.Rollback()
	// Serialize allocation and commit per account so a delta cursor cannot skip a late commit.
	var head int64
	if e = tx.QueryRow("SELECT id FROM blog_users WHERE id=$1 FOR UPDATE", a.owner).Scan(&head); e != nil {
		c.Status(500)
		return
	}
	var prev string
	e = tx.QueryRow("SELECT seq,COALESCE(active_path,'') FROM fluxnote_items WHERE owner=$1 AND item=$2", a.owner, in.ID).Scan(&head, &prev)
	if errors.Is(e, sql.ErrNoRows) {
		head = 0
	} else if e != nil {
		c.Status(500)
		return
	}
	key := strings.ToLower(norm.NFC.String(in.Path))
	if head != in.Base || in.Deleted && prev != key {
		c.JSON(409, gin.H{"error": "stale"})
		return
	}
	var hash, active any
	if !in.Deleted {
		var taken bool
		if tx.QueryRow("SELECT EXISTS(SELECT 1 FROM fluxnote_items WHERE owner=$1 AND active_path=$2 AND item<>$3)", a.owner, key, in.ID).Scan(&taken) != nil {
			c.Status(500)
			return
		}
		if taken {
			c.JSON(409, gin.H{"error": "path_taken"})
			return
		}
		active = key
		sum := sha256.Sum256(*in.Body)
		hash = hex.EncodeToString(sum[:])
		var known bool
		if tx.QueryRow("SELECT EXISTS(SELECT 1 FROM fluxnote_blobs WHERE owner=$1 AND hash=$2)",
			a.owner, hash).Scan(&known) != nil {
			c.Status(500)
			return
		}
		if !known {
			var usage int64
			if tx.QueryRow("SELECT COALESCE((SELECT bytes FROM fluxnote_usage WHERE owner=$1),0)", a.owner).Scan(&usage) != nil {
				c.Status(500)
				return
			}
			if usage+int64(len(*in.Body)) > maxStoredBytes {
				c.Status(http.StatusInsufficientStorage)
				return
			}
		}
		var inserted sql.Result
		inserted, e = tx.Exec("INSERT INTO fluxnote_blobs(owner,hash,body) VALUES($1,$2,$3) ON CONFLICT DO NOTHING",
			a.owner, hash, *in.Body)
		if e != nil {
			c.Status(500)
			return
		}
		if n, _ := inserted.RowsAffected(); n == 1 {
			_, e = tx.Exec(`INSERT INTO fluxnote_usage(owner,bytes) VALUES($1,$2)
 ON CONFLICT(owner) DO UPDATE SET bytes=fluxnote_usage.bytes+excluded.bytes`, a.owner, len(*in.Body))
			if e != nil {
				c.Status(500)
				return
			}
		}
	}
	var seq int64
	e = tx.QueryRow("INSERT INTO fluxnote_versions(owner,device,item,path,hash) VALUES($1,$2,$3,$4,$5) RETURNING seq", a.owner, a.device, in.ID, in.Path, hash).Scan(&seq)
	if e == nil {
		_, e = tx.Exec(`INSERT INTO fluxnote_items(owner,item,seq,active_path) VALUES($1,$2,$3,$4)
 ON CONFLICT(owner,item) DO UPDATE SET seq=excluded.seq,active_path=excluded.active_path`, a.owner, in.ID, seq, active)
	}
	if e != nil || tx.Commit() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, gin.H{"seq": seq})
}
