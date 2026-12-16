package fluxnote

// A version is kept while it is the head of its item, one of the newest keepVersions of
// its item, or younger than retainDays. A device that has been away longer than that falls
// back to a full comparison instead of a three-way merge, which is why the window is not
// the only thing keeping an ancestor alive.
const (
	retainDays   = 30
	keepVersions = 20
)

// collect drops replayed history and the blobs nothing points at any more, so an account
// that reaches its storage limit can keep writing instead of dead-ending on 507.
func (s server) collect(owner int64) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Versions reference blobs, so versions have to go first.
	old, err := tx.Exec(`DELETE FROM fluxnote_versions v
WHERE v.owner=$1
  AND v.created_at < now() - make_interval(days => $2)
  AND NOT EXISTS (SELECT 1 FROM fluxnote_items i
                  WHERE i.owner=v.owner AND i.item=v.item AND i.seq=v.seq)
  AND v.seq NOT IN (SELECT k.seq FROM (
        SELECT seq,row_number() OVER (PARTITION BY item ORDER BY seq DESC) rn
        FROM fluxnote_versions WHERE owner=$1) k WHERE k.rn<=$3)`, owner, retainDays, keepVersions)
	if err != nil {
		return 0, err
	}
	gone, err := tx.Exec(`DELETE FROM fluxnote_blobs b
WHERE b.owner=$1
  AND NOT EXISTS (SELECT 1 FROM fluxnote_versions v WHERE v.owner=b.owner AND v.hash=b.hash)`, owner)
	if err != nil {
		return 0, err
	}
	// Recompute rather than subtract: the counter must never drift from the rows.
	_, err = tx.Exec(`INSERT INTO fluxnote_usage(owner,bytes)
SELECT $1,COALESCE(SUM(octet_length(body)),0) FROM fluxnote_blobs WHERE owner=$1
ON CONFLICT(owner) DO UPDATE SET bytes=excluded.bytes`, owner)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	versions, _ := old.RowsAffected()
	blobs, _ := gone.RowsAffected()
	return versions + blobs, nil
}
