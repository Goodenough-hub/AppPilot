package fluxnote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"golang.org/x/net/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"apppilot-server/internal/blog"
	"apppilot-server/internal/db"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
)

func TestPaths(t *testing.T) {
	for _, p := range []string{"", "/etc/passwd", "../note", "a/../b", "a/.git/x", "a//b", "a:b", "a\\b", "a/", "."} {
		if valid(p) {
			t.Error(p)
		}
	}
	if !valid("归档/中文.md") {
		t.Fatal("unicode")
	}
}

type verifier struct{}

func (verifier) FindAdminCredentials(name string) (int64, string, error) {
	if name == "three" {
		return 3, "", nil
	}
	return 0, "", sql.ErrNoRows
}
func TestDevices(t *testing.T) {
	dsn := os.Getenv("FLUXNOTE_TEST_DSN")
	if dsn == "" {
		t.Skip("set FLUXNOTE_TEST_DSN to a disposable PostgreSQL database (keyword DSN)")
	}
	root, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	schema := fmt.Sprintf("fn_%d", time.Now().UnixNano())
	if _, e = root.Exec("CREATE SCHEMA " + schema); e != nil {
		t.Fatal(e)
	}
	defer root.Exec("DROP SCHEMA " + schema + " CASCADE")
	pg, e := sql.Open("postgres", dsn+" search_path="+schema)
	if e != nil {
		t.Fatal(e)
	}
	defer pg.Close()
	if e = db.MigrateBlog(pg); e != nil {
		t.Fatal(e)
	}
	if _, e = pg.Exec(`INSERT INTO blog_users(username,password_hash) VALUES('one','x'),('two','x'),('three','x')`); e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if e = db.MigrateFluxNote(pg); e != nil {
			t.Fatal(e)
		}
	}
	secret := strings.Repeat("s", 36)
	r := gin.New()
	Register(r.Group("/api/v1/fluxnote"), pg, secret, verifier{})
	call := func(method, p, key, b string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/fluxnote/"+p, bytes.NewBufferString(b))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	check := func(code int, method, p, key, b string) string {
		t.Helper()
		w := call(method, p, key, b)
		if w.Code != code {
			t.Fatalf("%s got %d want %d", p, w.Code, code)
		}
		return w.Body.String()
	}
	pair := func(owner int64) string {
		jwt, _, err := blog.GenerateToken(&blog.BlogUser{ID: owner}, secret)
		if err != nil {
			t.Fatal(err)
		}
		var a struct{ Token string }
		if json.Unmarshal([]byte(check(201, "POST", "devices", jwt, `{"name":"Mac"}`)), &a) != nil || a.Token == "" {
			t.Fatal("pair")
		}
		return a.Token
	}
	check(401, "POST", "devices", "fbt_cli", "{}")
	a, b, c := pair(1), pair(1), pair(2)
	id := "00000000-0000-4000-8000-000000000001"
	body := func(base int, s string) string {
		return fmt.Sprintf(`{"id":"%s","path":"笔记.md","base":%d,%s}`, id, base, s)
	}
	check(403, "GET", "drafts", a, "")
	check(204, "PATCH", "devices/1", a, `{"name":"studio"}`)
	check(404, "PATCH", "devices/1", c, `{"name":"other"}`)
	if !strings.Contains(check(200, "GET", "devices", a, ""), "studio") {
		t.Fatal("device name")
	}
	live := httptest.NewServer(r)
	defer live.Close()
	cfg, err := websocket.NewConfig("ws"+strings.TrimPrefix(live.URL, "http")+"/api/v1/fluxnote/ws", live.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Header.Set("Authorization", "Bearer "+a)
	sock, err := websocket.DialConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	sock.SetDeadline(time.Now().Add(7 * time.Second))
	var event string
	if err = websocket.Message.Receive(sock, &event); err != nil || event != "changed" {
		t.Fatal("websocket", err)
	}
	check(200, "POST", "items", a, body(0, `"body":"QQ=="`))
	if err = websocket.Message.Receive(sock, &event); err != nil || event != "changed" {
		t.Fatal("notification", err)
	}
	sock.Close()
	if check(200, "GET", "versions/1", b, "") != "A" {
		t.Fatal("download")
	}
	check(404, "GET", "versions/1", c, "")
	if check(200, "GET", "manifest", c, "") != "[]" {
		t.Fatal("isolation")
	}
	race := make(chan int, 2)
	for _, k := range []string{a, b} {
		go func() { race <- call(http.MethodPost, "items", k, body(1, `"body":"Qg=="`)).Code }()
	}
	x, y := <-race, <-race
	if !(x == 200 && y == 409 || x == 409 && y == 200) {
		t.Fatal(x, y)
	}
	check(200, "POST", "items", b, body(2, `"deleted":true`))
	if !strings.Contains(check(200, "GET", "manifest?after=2", a, ""), `"hash":""`) {
		t.Fatal("missing tombstone")
	}
	check(200, "POST", "items", a, body(3, `"body":"QQ=="`))
	if strings.Count(check(200, "GET", "history/"+id, a, ""), "seq") != 4 {
		t.Fatal("history")
	}
	var versions []struct {
		Seq, Device, Created, Bytes int64
		Hash                        string
	}
	if json.Unmarshal([]byte(check(200, "GET", "history/"+id, a, "")), &versions) != nil || len(versions) != 4 {
		t.Fatal("history payload")
	}
	if versions[0].Seq <= versions[3].Seq || versions[0].Created < 1 {
		t.Fatalf("history order or time: %+v", versions[0])
	}
	empty := 0
	for _, v := range versions {
		if v.Bytes == 0 {
			empty++
		}
	}
	// 只有墓碑没有正文，其余三次写入各 1 字节
	if empty != 1 || versions[0].Bytes != 1 {
		t.Fatalf("history sizes: %d empty, newest %d", empty, versions[0].Bytes)
	}
	if !strings.Contains(check(200, "GET", "head", a, ""), `"seq":4`) {
		t.Fatal("head")
	}
	if !strings.Contains(check(200, "GET", "head", c, ""), `"seq":0`) {
		t.Fatal("head isolation")
	}
	if check(200, "GET", "manifest?after=4", a, "") != "[]" {
		t.Fatal("delta past head")
	}
	if strings.Count(check(200, "GET", "manifest?after=3", a, ""), "seq") != 1 {
		t.Fatal("delta")
	}
	check(204, "DELETE", "devices/2", a, "")
	check(401, "GET", "manifest", b, "")
	repo := blog.NewRepository(pg)
	d, e := repo.CreateDraft(3, blog.Draft{Title: "test", Slug: "sync-test", Markdown: "first", Visibility: blog.VisibilityPublic})
	if e != nil {
		t.Fatal(e)
	}
	if e = repo.CreateCheckpoint(d); e != nil {
		t.Fatal(e)
	}
	if _, e = repo.PublishDraft(d.ID, blog.PublishRequest{}); e != nil {
		t.Fatal(e)
	}
	if _, e = updateBody(pg, 1, d.ID, d.Version, "wrong"); e != sql.ErrNoRows {
		t.Fatal("wrong owner", e)
	}
	for i := int64(0); i < 13; i++ {
		if _, e = updateBody(pg, 3, d.ID, d.Version+i, "private draft"); e != nil {
			t.Fatal(e)
		}
	}
	draft, e := repo.GetDraft(3, d.ID)
	if e != nil {
		t.Fatal(e)
	}
	if e = repo.CreateCheckpoint(draft); e != nil {
		t.Fatal(e)
	}
	public, e := repo.GetPublishedPublicBySlug(d.Slug)
	if e != nil || public.Markdown != "first" {
		t.Fatal("published body changed", e)
	}
	if _, n, e := repo.SearchPublic("private draft", nil, 10, 0); e != nil || n != 0 {
		t.Fatal("search leaked", e)
	}
	// 回收只清旧版本与无人引用的正文，最新 20 版和 head 保留，用量计数必须和实际字节一致
	keep := "00000000-0000-4000-8000-0000000000aa"
	put := func(base int64, body string) int64 {
		w := call(http.MethodPost, "items", a,
			fmt.Sprintf(`{"id":"%s","path":"回收.md","base":%d,"body":"%s"}`, keep, base, body))
		if w.Code != 200 {
			t.Fatalf("put %d %s", w.Code, w.Body.String())
		}
		var out struct{ Seq int64 }
		if json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatal("seq")
		}
		return out.Seq
	}
	usage := func() int64 {
		t.Helper()
		var counted, actual int64
		if e := pg.QueryRow("SELECT bytes FROM fluxnote_usage WHERE owner=1").Scan(&counted); e != nil {
			t.Fatal(e)
		}
		if e := pg.QueryRow("SELECT COALESCE(SUM(octet_length(body)),0) FROM fluxnote_blobs WHERE owner=1").Scan(&actual); e != nil {
			t.Fatal(e)
		}
		if counted != actual {
			t.Fatalf("usage %d != %d", counted, actual)
		}
		return counted
	}
	seqs := make([]int64, 0, 22)
	for i := 0; i < 22; i++ {
		base := int64(0)
		if i > 0 {
			base = seqs[i-1]
		}
		seqs = append(seqs, put(base, base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("v%02d", i)))))
	}
	for _, seq := range seqs[:2] {
		if _, e = pg.Exec("UPDATE fluxnote_versions SET created_at=now()-interval '40 days' WHERE seq=$1", seq); e != nil {
			t.Fatal(e)
		}
	}
	before := usage()
	admin := server{db: pg, secret: secret, admin: verifier{}}
	if _, e = admin.collect(1); e != nil {
		t.Fatal(e)
	}
	for _, gone := range seqs[:2] {
		var n int
		if e = pg.QueryRow("SELECT count(*) FROM fluxnote_versions WHERE seq=$1", gone).Scan(&n); e != nil || n != 0 {
			t.Fatal("old version survived", e)
		}
	}
	var kept, orphans int
	if e = pg.QueryRow("SELECT count(*) FROM fluxnote_versions WHERE owner=1 AND item=$1", keep).Scan(&kept); e != nil || kept != 20 {
		t.Fatalf("kept %d versions", kept)
	}
	if e = pg.QueryRow("SELECT count(*) FROM fluxnote_versions WHERE seq=$1", seqs[21]).Scan(&kept); e != nil || kept != 1 {
		t.Fatal("head dropped", e)
	}
	if e = pg.QueryRow(`SELECT count(*) FROM fluxnote_blobs b WHERE b.owner=1 AND NOT EXISTS
 (SELECT 1 FROM fluxnote_versions v WHERE v.owner=b.owner AND v.hash=b.hash)`).Scan(&orphans); e != nil || orphans != 0 {
		t.Fatal("orphan blob", e)
	}
	if after := usage(); after != before-6 {
		t.Fatalf("collection freed %d bytes, want 6", before-after)
	}
	put(seqs[21], base64.StdEncoding.EncodeToString([]byte("v21")))
	if usage() != before-6 {
		t.Fatal("duplicate body charged twice")
	}
	var reported struct{ Used, Limit int64 }
	if json.Unmarshal([]byte(check(200, "GET", "usage", a, "")), &reported) != nil {
		t.Fatal("usage payload")
	}
	if reported.Used != usage() || reported.Limit != maxStoredBytes {
		t.Fatalf("usage reported %+v", reported)
	}
	// 回收站：删除可列出并恢复，恢复后对别的设备就是一个普通新版本
	slot := "00000000-0000-4000-8000-0000000000bb"
	var written struct{ Seq int64 }
	if json.Unmarshal([]byte(check(200, "POST", "items", a,
		fmt.Sprintf(`{"id":"%s","path":"回收站.md","base":0,"body":"Z29uZQ=="}`, slot))), &written) != nil {
		t.Fatal("write before delete")
	}
	check(200, "POST", "items", a,
		fmt.Sprintf(`{"id":"%s","path":"回收站.md","base":%d,"deleted":true}`, slot, written.Seq))
	if !strings.Contains(check(200, "GET", "trash", a, ""), "回收站.md") {
		t.Fatal("deletion missing from trash")
	}
	check(404, "POST", "trash/"+slot+"/restore", c, "")
	restored := check(200, "POST", "trash/"+slot+"/restore", a, "")
	if strings.Contains(check(200, "GET", "trash", a, ""), "回收站.md") {
		t.Fatal("restored item still listed")
	}
	var back struct{ Seq int64 }
	if json.Unmarshal([]byte(restored), &back) != nil {
		t.Fatal("restore payload")
	}
	if check(200, "GET", fmt.Sprintf("versions/%d", back.Seq), a, "") != "gone" {
		t.Fatal("restored body")
	}
	check(409, "POST", "trash/"+slot+"/restore", a, "")
	// 服务器每日备份：归档可下载、内容与当前库一致、同一账号同一天只生成一次
	t.Setenv("FLUXNOTE_BACKUP_DIR", t.TempDir())
	archive := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fluxnote/backup", nil)
	req.Header.Set("Authorization", "Bearer "+a)
	r.ServeHTTP(archive, req)
	if archive.Code != 200 {
		t.Fatalf("backup %d %s", archive.Code, archive.Body.String())
	}
	var run struct {
		ID, Bytes, Created int64
		Items              int
		Digest, Day        string
	}
	if json.Unmarshal(archive.Body.Bytes(), &run) != nil || run.ID == 0 || run.Digest == "" {
		t.Fatal("backup payload")
	}
	again := httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/fluxnote/backup", nil)
	req.Header.Set("Authorization", "Bearer "+a)
	r.ServeHTTP(again, req)
	if again.Code != 200 || !strings.Contains(again.Body.String(), fmt.Sprintf(`"id":%d`, run.ID)) {
		t.Fatalf("same day must reuse the run: %s", again.Body.String())
	}
	if !strings.Contains(check(200, "GET", "backups", a, ""), run.Digest) {
		t.Fatal("run missing from list")
	}
	download := call(http.MethodGet, fmt.Sprintf("backups/%d", run.ID), a, "")
	if download.Code != 200 {
		t.Fatalf("download %d", download.Code)
	}
	archiveBody := download.Body.Bytes()
	sum := sha256.Sum256(archiveBody)
	if hex.EncodeToString(sum[:]) != run.Digest {
		t.Fatal("archive digest mismatch")
	}
	if int64(len(archiveBody)) != run.Bytes {
		t.Fatalf("archive size %d != %d", len(archiveBody), run.Bytes)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archiveBody))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	seen := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, _ := io.ReadAll(tr)
		seen[h.Name] = string(content)
	}
	if seen["manifest.json"] == "" {
		t.Fatal("manifest missing")
	}
	if _, ok := seen["回收站.md"]; !ok {
		names := make([]string, 0, len(seen))
		for name := range seen {
			names = append(names, name)
		}
		sort.Strings(names)
		t.Fatalf("note missing from archive: %v", names)
	}
	if _, ok := seen["files/vault/library"]; ok {
		t.Fatal("archive must not carry an absent vault")
	}
	// 保留策略按份数而不是按年龄：离线一个月也留 7 份，而不是一份不剩
	for i := 1; i <= 9; i++ {
		day := time.Now().UTC().AddDate(0, 0, -i).Format("2006-01-02")
		if _, e = pg.Exec(`INSERT INTO fluxnote_backup_runs(owner,day,bytes,items,digest)
 VALUES(1,$1,1,1,$2)`, day, "digest-"+day); e != nil {
			t.Fatal(e)
		}
	}
	if _, e = admin.collectBackups(1); e != nil {
		t.Fatal(e)
	}
	var retained int
	if e = pg.QueryRow("SELECT count(*) FROM fluxnote_backup_runs WHERE owner=1").Scan(&retained); e != nil || retained != backupKeep {
		t.Fatalf("kept %d runs", retained)
	}
	if check(200, "GET", "backups", a, "") == "[]" {
		t.Fatal("runs dropped entirely")
	}
	if tool := os.Getenv("FLUXNOTE_TEST_CLIENT"); tool != "" {
		ts := httptest.NewServer(r)
		defer ts.Close()
		cmd := exec.Command(tool, ts.URL)
		cmd.Env = append(os.Environ(), "FN_A="+pair(3), "FN_B="+pair(3))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		} else {
			t.Log(string(out))
		}
	}
}
