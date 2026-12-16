package fluxnote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// A daily archive is written beside the database, not inside it: the reason to keep it is
// that the live rows can be wrong. Only the newest runs are kept, so the copy cannot grow
// without bound, and the newest run of a day is never replaced by a later one.
const (
	backupKeep = 7
	backupDir  = "FLUXNOTE_BACKUP_DIR"
)

type backupRun struct {
	ID      int64  `json:"id"`
	Day     string `json:"day"`
	Created int64  `json:"created"`
	Bytes   int64  `json:"bytes"`
	Items   int    `json:"items"`
	Digest  string `json:"digest"`
}

func (s server) backupRoot() (string, error) {
	dir := os.Getenv(backupDir)
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "fluxnote-backups")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (s server) archivePath(owner, id int64) (string, error) {
	root, err := s.backupRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, strconv.FormatInt(owner, 10), strconv.FormatInt(id, 10)+".tar.gz"), nil
}

// backup creates today's archive if it does not exist yet. A client triggers it, so a Mac
// that was asleep at 03:00 still gets a current copy when it next runs.
func (s server) backup(c *gin.Context) {
	a := auth(c)
	day := time.Now().UTC().Format("2006-01-02")
	var run backupRun
	e := s.db.QueryRow(`SELECT id,to_char(day,'YYYY-MM-DD'),extract(epoch from created_at)::bigint,bytes,items,digest
 FROM fluxnote_backup_runs WHERE owner=$1 AND day=$2`, a.owner, day).
		Scan(&run.ID, &run.Day, &run.Created, &run.Bytes, &run.Items, &run.Digest)
	if e == nil {
		c.JSON(200, run)
		return
	}
	if !errors.Is(e, sql.ErrNoRows) {
		c.Status(500)
		return
	}
	built, e := s.build(a.owner, day)
	if errors.Is(e, errNothingToSave) {
		c.Status(http.StatusNoContent)
		return
	}
	if e != nil {
		c.Status(500)
		return
	}
	c.JSON(200, built)
}

var errNothingToSave = errors.New("empty")

// The archive holds what a restore needs and nothing that only the database knows:
// every current file, the settings rows and the memo container, plus the draft bodies.
func (s server) build(owner int64, day string) (backupRun, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return backupRun{}, err
	}
	defer tx.Rollback()
	// One writer per account keeps the snapshot consistent with the seq it records.
	var locked int64
	if err = tx.QueryRow("SELECT id FROM blog_users WHERE id=$1 FOR UPDATE", owner).Scan(&locked); err != nil {
		return backupRun{}, err
	}
	rows, err := tx.Query(`SELECT v.path,COALESCE(v.hash,''),v.seq,b.body
 FROM fluxnote_items i JOIN fluxnote_versions v ON v.seq=i.seq
 LEFT JOIN fluxnote_blobs b ON b.owner=v.owner AND b.hash=v.hash
 WHERE i.owner=$1 AND i.active_path IS NOT NULL ORDER BY v.path`, owner)
	if err != nil {
		return backupRun{}, err
	}
	type entry struct {
		path string
		seq  int64
		body []byte
	}
	var entries []entry
	for rows.Next() {
		var e entry
		var hash string
		if err = rows.Scan(&e.path, &hash, &e.seq, &e.body); err != nil {
			rows.Close()
			return backupRun{}, err
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return backupRun{}, err
	}
	drafts, err := tx.Query(`SELECT id,slug,title,description,markdown,status,visibility,kind,version
 FROM blog_drafts WHERE user_id=$1 ORDER BY id`, owner)
	if err != nil {
		return backupRun{}, err
	}
	type draftRow struct {
		ID                                 int64
		Slug, Title, Description, Markdown string
		Status, Visibility, Kind           string
		Version                            int64
	}
	var posts []draftRow
	for drafts.Next() {
		var d draftRow
		if err = drafts.Scan(&d.ID, &d.Slug, &d.Title, &d.Description, &d.Markdown, &d.Status, &d.Visibility, &d.Kind, &d.Version); err != nil {
			drafts.Close()
			return backupRun{}, err
		}
		posts = append(posts, d)
	}
	drafts.Close()
	if err = drafts.Err(); err != nil {
		return backupRun{}, err
	}
	if len(entries) == 0 && len(posts) == 0 {
		return backupRun{}, errNothingToSave
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write := func(name string, body []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)),
			ModTime: time.Now(), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(body)
		return err
	}
	// Entries keep the namespace the server already stores them under, so an archive is a
	// literal dump of files/, settings/ and vault/ rather than a third layout to learn.
	for _, e := range entries {
		if e.body == nil {
			continue
		}
		if err = write(e.path, e.body); err != nil {
			return backupRun{}, err
		}
	}
	for _, d := range posts {
		body, err := json.Marshal(d)
		if err != nil {
			return backupRun{}, err
		}
		if err = write("drafts/"+d.Slug+".json", body); err != nil {
			return backupRun{}, err
		}
	}
	manifest, err := json.Marshal(gin.H{"owner": owner, "day": day, "files": len(entries), "drafts": len(posts)})
	if err != nil {
		return backupRun{}, err
	}
	if err = write("manifest.json", manifest); err != nil {
		return backupRun{}, err
	}
	if err = tw.Close(); err != nil {
		return backupRun{}, err
	}
	if err = gz.Close(); err != nil {
		return backupRun{}, err
	}
	sum := sha256.Sum256(buf.Bytes())
	run := backupRun{Day: day, Bytes: int64(buf.Len()), Items: len(entries) + len(posts),
		Digest: hex.EncodeToString(sum[:]), Created: time.Now().Unix()}
	if err = tx.QueryRow(`INSERT INTO fluxnote_backup_runs(owner,day,bytes,items,digest)
 VALUES($1,$2,$3,$4,$5) ON CONFLICT(owner,day) DO UPDATE SET bytes=excluded.bytes,items=excluded.items,digest=excluded.digest
 RETURNING id`, owner, day, run.Bytes, run.Items, run.Digest).Scan(&run.ID); err != nil {
		return backupRun{}, err
	}
	if err = tx.Commit(); err != nil {
		return backupRun{}, err
	}
	path, err := s.archivePath(owner, run.ID)
	if err != nil {
		return backupRun{}, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return backupRun{}, err
	}
	if err = os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		return backupRun{}, err
	}
	if _, err = s.collectBackups(owner); err != nil {
		return run, err
	}
	return run, nil
}

func (s server) backups(c *gin.Context) {
	rows, err := s.db.Query(`SELECT id,to_char(day,'YYYY-MM-DD'),extract(epoch from created_at)::bigint,bytes,items,digest
 FROM fluxnote_backup_runs WHERE owner=$1 ORDER BY day DESC`, auth(c).owner)
	if err != nil {
		c.Status(500)
		return
	}
	defer rows.Close()
	out := []backupRun{}
	for rows.Next() {
		var run backupRun
		if rows.Scan(&run.ID, &run.Day, &run.Created, &run.Bytes, &run.Items, &run.Digest) != nil {
			c.Status(500)
			return
		}
		out = append(out, run)
	}
	if rows.Err() != nil {
		c.Status(500)
		return
	}
	c.JSON(200, out)
}

func (s server) downloadBackup(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		c.Status(400)
		return
	}
	var digest string
	if err = s.db.QueryRow("SELECT digest FROM fluxnote_backup_runs WHERE owner=$1 AND id=$2",
		auth(c).owner, id).Scan(&digest); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.Status(404)
		} else {
			c.Status(500)
		}
		return
	}
	path, err := s.archivePath(auth(c).owner, id)
	if err != nil {
		c.Status(500)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		// The row outlived its archive: say so instead of serving an empty file.
		c.Status(http.StatusGone)
		return
	}
	defer file.Close()
	c.Header("Content-Disposition", `attachment; filename="`+digest[:12]+`.tar.gz"`)
	c.Header("X-Content-SHA256", digest)
	c.DataFromReader(200, -1, "application/gzip", file, nil)
}

// Retention is by row count, not by age: a server that was offline for a month keeps seven
// copies instead of zero, which is the case that matters before an upgrade.
func (s server) collectBackups(owner int64) (int, error) {
	rows, err := s.db.Query(`SELECT id FROM fluxnote_backup_runs WHERE owner=$1
 ORDER BY day DESC OFFSET $2`, owner, backupKeep)
	if err != nil {
		return 0, err
	}
	var drop []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		drop = append(drop, id)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range drop {
		if path, e := s.archivePath(owner, id); e == nil {
			_ = os.Remove(path)
		}
		if _, err = s.db.Exec("DELETE FROM fluxnote_backup_runs WHERE owner=$1 AND id=$2", owner, id); err != nil {
			return 0, err
		}
	}
	return len(drop), nil
}
