package main

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

var db *sql.DB

func openDB(path string) error {
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=on&_synchronous=NORMAL", path)
	var err error
	db, err = sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(0)
	return db.Ping()
}

func initDB() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS wanted_items (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			seerr_request_id INTEGER,
			media_type TEXT NOT NULL,
			tmdb_id INTEGER NOT NULL DEFAULT 0,
			tvdb_id INTEGER NOT NULL DEFAULT 0,
			imdb_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL,
			year INTEGER NOT NULL DEFAULT 0,
			season INTEGER NOT NULL DEFAULT 0,
			episode INTEGER NOT NULL DEFAULT 0,
			episode_title TEXT NOT NULL DEFAULT '',
			air_date TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'wanted',
			retry_count INTEGER NOT NULL DEFAULT 0,
			next_search_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(media_type, tmdb_id, season, episode)
		)`,
		`CREATE TABLE IF NOT EXISTS grab_history (
			guid TEXT PRIMARY KEY,
			wanted_id INTEGER NOT NULL,
			indexer_id INTEGER NOT NULL DEFAULT 0,
			indexer TEXT NOT NULL DEFAULT '',
			release_title TEXT NOT NULL,
			sab_nzo_id TEXT NOT NULL DEFAULT '',
			storage_path TEXT NOT NULL DEFAULT '',
			size_bytes INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'sent',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(wanted_id) REFERENCES wanted_items(id)
		)`,
		`CREATE TABLE IF NOT EXISTS transcode_jobs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			wanted_id INTEGER NOT NULL,
			media_type TEXT NOT NULL DEFAULT '',
			source_path TEXT NOT NULL DEFAULT '',
			dest_path TEXT NOT NULL DEFAULT '',
			worker_node TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			stage TEXT NOT NULL DEFAULT 'queued',
			error_msg TEXT NOT NULL DEFAULT '',
			source_bytes INTEGER NOT NULL DEFAULT 0,
			output_bytes INTEGER NOT NULL DEFAULT 0,
			duration_sec REAL NOT NULL DEFAULT 0,
			started_at DATETIME,
			finished_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY(wanted_id) REFERENCES wanted_items(id)
		)`,
		`CREATE TABLE IF NOT EXISTS activity_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL DEFAULT 'event',
			level TEXT NOT NULL DEFAULT 'info',
			message TEXT NOT NULL,
			wanted_id INTEGER NOT NULL DEFAULT 0,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wanted_status ON wanted_items(status, next_search_at)`,
		`CREATE INDEX IF NOT EXISTS idx_grabs_wanted ON grab_history(wanted_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_jobs_status ON transcode_jobs(status, id)`,
		`CREATE INDEX IF NOT EXISTS idx_activity_created ON activity_log(created_at)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	return nil
}

// ---------- wanted_items ----------

type WantedItem struct {
	ID             int64     `json:"id"`
	SeerrRequestID int64     `json:"seerr_request_id"`
	MediaType      string    `json:"media_type"`
	TmdbID         int64     `json:"tmdb_id"`
	TvdbID         int64     `json:"tvdb_id"`
	ImdbID         string    `json:"imdb_id"`
	Title          string    `json:"title"`
	Year           int       `json:"year"`
	Season         int       `json:"season"`
	Episode        int       `json:"episode"`
	EpisodeTitle   string    `json:"episode_title"`
	AirDate        string    `json:"air_date"`
	Status         string    `json:"status"`
	RetryCount     int       `json:"retry_count"`
	NextSearchAt   time.Time `json:"next_search_at"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

const wantedCols = `id, COALESCE(seerr_request_id,0), media_type, tmdb_id, tvdb_id, imdb_id,
	title, year, season, episode, episode_title, air_date, status, retry_count,
	next_search_at, created_at, updated_at`

type rowsScanner interface {
	Scan(dest ...any) error
}

func scanWanted(s rowsScanner) (*WantedItem, error) {
	w := &WantedItem{}
	err := s.Scan(&w.ID, &w.SeerrRequestID, &w.MediaType, &w.TmdbID, &w.TvdbID, &w.ImdbID,
		&w.Title, &w.Year, &w.Season, &w.Episode, &w.EpisodeTitle, &w.AirDate,
		&w.Status, &w.RetryCount, &w.NextSearchAt, &w.CreatedAt, &w.UpdatedAt)
	return w, err
}

func insertWanted(w *WantedItem) (bool, error) {
	res, err := db.Exec(`INSERT OR IGNORE INTO wanted_items
		(seerr_request_id, media_type, tmdb_id, tvdb_id, imdb_id, title, year, season, episode,
		 episode_title, air_date, status, retry_count, next_search_at, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,'wanted',0,?,?,?)`,
		w.SeerrRequestID, w.MediaType, w.TmdbID, w.TvdbID, w.ImdbID, w.Title, w.Year,
		w.Season, w.Episode, w.EpisodeTitle, w.AirDate, time.Now(), time.Now(), time.Now())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func dueWanted(limit int) ([]*WantedItem, error) {
	rows, err := db.Query(`SELECT `+wantedCols+` FROM wanted_items
		WHERE status='wanted' AND next_search_at <= ?
		ORDER BY next_search_at ASC, id ASC LIMIT ?`, time.Now(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WantedItem
	for rows.Next() {
		w, err := scanWanted(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func listWanted(filter string, limit int) ([]*WantedItem, error) {
	where := ""
	args := []any{}
	switch filter {
	case "", "all":
	case "movie", "tv":
		where = " WHERE media_type = ?"
		args = append(args, filter)
	case "wanted", "grabbed", "transcoding", "fulfilled", "failed":
		where = " WHERE status = ?"
		args = append(args, filter)
	}
	args = append(args, limit)
	rows, err := db.Query(`SELECT `+wantedCols+` FROM wanted_items`+where+
		` ORDER BY updated_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WantedItem
	for rows.Next() {
		w, err := scanWanted(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func getWanted(id int64) (*WantedItem, error) {
	row := db.QueryRow(`SELECT `+wantedCols+` FROM wanted_items WHERE id = ?`, id)
	w, err := scanWanted(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return w, err
}

func updateWantedStatus(id int64, status string) error {
	_, err := db.Exec(`UPDATE wanted_items SET status=?, updated_at=? WHERE id=?`, status, time.Now(), id)
	return err
}

func setWantedNextSearch(id int64, at time.Time) error {
	_, err := db.Exec(`UPDATE wanted_items SET next_search_at=?, updated_at=? WHERE id=?`, at, time.Now(), id)
	return err
}

// bumpRetry schedules the next search with exponential backoff (15m -> 6h) or
// marks the item failed once MaxRetry is reached.
func bumpRetry(w *WantedItem) {
	retry := w.RetryCount + 1
	if cfg().MaxRetry > 0 && retry >= cfg().MaxRetry {
		db.Exec(`UPDATE wanted_items SET retry_count=?, status='failed', updated_at=? WHERE id=?`,
			retry, time.Now(), w.ID)
		return
	}
	delay := 15 * time.Minute
	for i := 1; i < retry && delay < 6*time.Hour; i++ {
		delay *= 2
	}
	if delay > 6*time.Hour {
		delay = 6 * time.Hour
	}
	db.Exec(`UPDATE wanted_items SET retry_count=?, next_search_at=?, updated_at=? WHERE id=?`,
		retry, time.Now().Add(delay), time.Now(), w.ID)
}

func countWantedByStatus() map[string]int {
	out := map[string]int{}
	rows, err := db.Query(`SELECT status, COUNT(*) FROM wanted_items GROUP BY status`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if rows.Scan(&status, &n) == nil {
			out[status] = n
		}
	}
	return out
}

// ---------- grab_history ----------

type Grab struct {
	GUID         string    `json:"guid"`
	WantedID     int64     `json:"wanted_id"`
	IndexerID    int64     `json:"indexer_id"`
	Indexer      string    `json:"indexer"`
	ReleaseTitle string    `json:"release_title"`
	SabNzoID     string    `json:"sab_nzo_id"`
	StoragePath  string    `json:"storage_path"`
	SizeBytes    int64     `json:"size_bytes"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

const grabCols = `guid, wanted_id, indexer_id, indexer, release_title, sab_nzo_id, storage_path, size_bytes, status, created_at, updated_at`

func scanGrab(s rowsScanner) (*Grab, error) {
	g := &Grab{}
	err := s.Scan(&g.GUID, &g.WantedID, &g.IndexerID, &g.Indexer, &g.ReleaseTitle,
		&g.SabNzoID, &g.StoragePath, &g.SizeBytes, &g.Status, &g.CreatedAt, &g.UpdatedAt)
	return g, err
}

func insertGrab(g *Grab) error {
	_, err := db.Exec(`INSERT INTO grab_history
		(guid, wanted_id, indexer_id, indexer, release_title, sab_nzo_id, storage_path, size_bytes, status, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(guid) DO UPDATE SET
			wanted_id=excluded.wanted_id, indexer_id=excluded.indexer_id, indexer=excluded.indexer,
			release_title=excluded.release_title, sab_nzo_id=excluded.sab_nzo_id,
			storage_path=excluded.storage_path, size_bytes=excluded.size_bytes,
			status=excluded.status, updated_at=excluded.updated_at`,
		g.GUID, g.WantedID, g.IndexerID, g.Indexer, g.ReleaseTitle, g.SabNzoID,
		g.StoragePath, g.SizeBytes, g.Status, time.Now(), time.Now())
	return err
}

func updateGrab(guid, status, storage string) error {
	_, err := db.Exec(`UPDATE grab_history SET status=?, storage_path=?, updated_at=? WHERE guid=?`,
		status, storage, time.Now(), guid)
	return err
}

func grabbedGUIDs() map[string]bool {
	out := map[string]bool{}
	// "missing" grabs are retired so a re-queued item can download the same
	// release again after its library file disappears. Failed releases stay in
	// the set so a bad release is never retried automatically.
	rows, err := db.Query(`SELECT guid FROM grab_history WHERE status <> 'missing'`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var g string
		if rows.Scan(&g) == nil {
			out[g] = true
		}
	}
	return out
}

func latestGrab(wantedID int64, status string) (*Grab, error) {
	row := db.QueryRow(`SELECT `+grabCols+` FROM grab_history WHERE wanted_id=? AND status=? ORDER BY created_at DESC, rowid DESC LIMIT 1`, wantedID, status)
	g, err := scanGrab(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return g, err
}

func grabByNzo(nzo string) (*Grab, error) {
	row := db.QueryRow(`SELECT `+grabCols+` FROM grab_history WHERE sab_nzo_id=? LIMIT 1`, nzo)
	g, err := scanGrab(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return g, err
}

func listGrabs(limit int) ([]*Grab, error) {
	rows, err := db.Query(`SELECT `+grabCols+` FROM grab_history ORDER BY updated_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Grab
	for rows.Next() {
		g, err := scanGrab(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func grabsForWanted(id int64) []*Grab {
	rows, err := db.Query(`SELECT `+grabCols+` FROM grab_history WHERE wanted_id=? ORDER BY created_at DESC, rowid DESC LIMIT 25`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*Grab
	for rows.Next() {
		if g, err := scanGrab(rows); err == nil {
			out = append(out, g)
		}
	}
	return out
}

// ---------- transcode_jobs ----------

type TranscodeJob struct {
	ID          int64      `json:"id"`
	WantedID    int64      `json:"wanted_id"`
	MediaType   string     `json:"media_type"`
	SourcePath  string     `json:"source_path"`
	DestPath    string     `json:"dest_path"`
	WorkerNode  string     `json:"worker_node"`
	Status      string     `json:"status"`
	Stage       string     `json:"stage"`
	ErrorMsg    string     `json:"error_msg"`
	SourceBytes int64      `json:"source_bytes"`
	OutputBytes int64      `json:"output_bytes"`
	DurationSec float64    `json:"duration_sec"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	CreatedAt   time.Time  `json:"created_at"`

	Title        string `json:"title,omitempty"`
	Season       int    `json:"season,omitempty"`
	Episode      int    `json:"episode,omitempty"`
	EpisodeTitle string `json:"episode_title,omitempty"`
}

const jobCols = `j.id, j.wanted_id, j.media_type, j.source_path, j.dest_path, j.worker_node,
	j.status, j.stage, j.error_msg, j.source_bytes, j.output_bytes, j.duration_sec,
	j.started_at, j.finished_at, j.created_at,
	COALESCE(w.title,''), COALESCE(w.season,0), COALESCE(w.episode,0), COALESCE(w.episode_title,'')`

func scanJob(s rowsScanner) (*TranscodeJob, error) {
	j := &TranscodeJob{}
	var started, finished sql.NullTime
	err := s.Scan(&j.ID, &j.WantedID, &j.MediaType, &j.SourcePath, &j.DestPath, &j.WorkerNode,
		&j.Status, &j.Stage, &j.ErrorMsg, &j.SourceBytes, &j.OutputBytes, &j.DurationSec,
		&started, &finished, &j.CreatedAt, &j.Title, &j.Season, &j.Episode, &j.EpisodeTitle)
	if err != nil {
		return nil, err
	}
	if started.Valid {
		j.StartedAt = &started.Time
	}
	if finished.Valid {
		j.FinishedAt = &finished.Time
	}
	return j, nil
}

func insertJob(j *TranscodeJob) (int64, error) {
	res, err := db.Exec(`INSERT INTO transcode_jobs
		(wanted_id, media_type, source_path, dest_path, worker_node, status, stage, created_at)
		VALUES (?,?,?,?,?,'queued','queued',?)`,
		j.WantedID, j.MediaType, j.SourcePath, j.DestPath, j.WorkerNode, time.Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func upsertJob(j *TranscodeJob) error {
	_, err := db.Exec(`INSERT OR REPLACE INTO transcode_jobs
		(id, wanted_id, media_type, source_path, dest_path, worker_node, status, stage, created_at)
		VALUES (?,?,?,?,?,?,'queued','queued',?)`,
		j.ID, j.WantedID, j.MediaType, j.SourcePath, j.DestPath, j.WorkerNode, time.Now())
	return err
}

func queuedJobs(limit int) ([]*TranscodeJob, error) {
	rows, err := db.Query(`SELECT `+jobCols+` FROM transcode_jobs j LEFT JOIN wanted_items w ON w.id=j.wanted_id
		WHERE j.status='queued' ORDER BY j.id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TranscodeJob
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func getJob(id int64) (*TranscodeJob, error) {
	row := db.QueryRow(`SELECT `+jobCols+` FROM transcode_jobs j LEFT JOIN wanted_items w ON w.id=j.wanted_id WHERE j.id=?`, id)
	j, err := scanJob(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return j, err
}

func markJobRunning(id int64) {
	db.Exec(`UPDATE transcode_jobs SET status='running', stage='encoding', started_at=? WHERE id=? AND status='queued'`,
		time.Now(), id)
}

func setJobStage(id int64, stage string) {
	db.Exec(`UPDATE transcode_jobs SET stage=? WHERE id=?`, stage, id)
}

func finishJob(id int64, status, stage, errMsg string, sourceBytes, outputBytes int64, durationSec float64) {
	db.Exec(`UPDATE transcode_jobs SET status=?, stage=?, error_msg=?, source_bytes=?, output_bytes=?, duration_sec=?, finished_at=? WHERE id=?`,
		status, stage, errMsg, sourceBytes, outputBytes, durationSec, time.Now(), id)
}

func listJobs(limit int, status string) ([]*TranscodeJob, error) {
	q := `SELECT ` + jobCols + ` FROM transcode_jobs j LEFT JOIN wanted_items w ON w.id=j.wanted_id`
	args := []any{}
	if status != "" {
		q += ` WHERE j.status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY j.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*TranscodeJob
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func jobsForWanted(id int64) []*TranscodeJob {
	rows, err := db.Query(`SELECT `+jobCols+` FROM transcode_jobs j LEFT JOIN wanted_items w ON w.id=j.wanted_id WHERE j.wanted_id=? ORDER BY j.id DESC LIMIT 10`, id)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []*TranscodeJob
	for rows.Next() {
		if j, err := scanJob(rows); err == nil {
			out = append(out, j)
		}
	}
	return out
}

// requeueLocalStuckJobs re-queues local jobs that were mid-encode when the
// process died, so a restart never leaves them stuck in "running".
func requeueLocalStuckJobs() {
	db.Exec(`UPDATE transcode_jobs SET status='queued', stage='queued', error_msg='requeued after restart' WHERE status='running' AND worker_node=?`, cfg().NodeName)
}

// watchdogStuckRemoteJobs errors out remote jobs that never reported back.
func watchdogStuckRemoteJobs() {
	mins := cfg().WorkerTimeoutMin
	if mins <= 0 {
		mins = 90
	}
	db.Exec(`UPDATE transcode_jobs SET status='error', stage='error', error_msg=?, finished_at=?
		WHERE status='running' AND worker_node<>? AND started_at IS NOT NULL AND started_at < ?`,
		fmt.Sprintf("watchdog: no worker heartbeat for %dm", mins),
		time.Now(), cfg().NodeName, time.Now().Add(-time.Duration(mins)*time.Minute))
}

// ---------- activity_log ----------

type Activity struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	WantedID  int64     `json:"wanted_id"`
	CreatedAt time.Time `json:"created_at"`
}

func addActivity(kind, level, message string, wantedID int64) *Activity {
	a := &Activity{Kind: kind, Level: level, Message: message, WantedID: wantedID, CreatedAt: time.Now()}
	res, err := db.Exec(`INSERT INTO activity_log (kind, level, message, wanted_id, created_at) VALUES (?,?,?,?,?)`,
		kind, level, message, wantedID, a.CreatedAt)
	if err == nil {
		a.ID, _ = res.LastInsertId()
	}
	publishActivity(a)
	return a
}

func listActivity(kind string, limit int) ([]*Activity, error) {
	q := `SELECT id, kind, level, message, wanted_id, created_at FROM activity_log`
	args := []any{}
	if kind != "" {
		q += ` WHERE kind = ?`
		args = append(args, kind)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Activity
	for rows.Next() {
		a := &Activity{}
		if err := rows.Scan(&a.ID, &a.Kind, &a.Level, &a.Message, &a.WantedID, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- aggregate stats ----------

func storageStatsFull() (savedBytes, totalSource, totalOutput int64, done24h int) {
	row := db.QueryRow(`SELECT COALESCE(SUM(source_bytes),0), COALESCE(SUM(output_bytes),0)
		FROM transcode_jobs WHERE status='done'`)
	row.Scan(&totalSource, &totalOutput)
	savedBytes = totalSource - totalOutput
	row = db.QueryRow(`SELECT COUNT(*) FROM transcode_jobs WHERE status='done' AND finished_at >= ?`, time.Now().Add(-24*time.Hour))
	row.Scan(&done24h)
	return
}

// pruneActivity keeps the activity feed bounded so the DB and the live
// dashboard do not grow without limit over months of operation.
func pruneActivity(keep int) {
	if keep < 100 {
		keep = 100
	}
	db.Exec(`DELETE FROM activity_log WHERE id NOT IN (
		SELECT id FROM activity_log ORDER BY id DESC LIMIT ?)`, keep)
}

// wantedExists reports whether a specific episode/movie row already exists, so
// the Seerr poller can skip enrichment calls for requests it already has.
func wantedExists(mediaType string, tmdbID int64, season, episode int) bool {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM wanted_items
		WHERE media_type=? AND tmdb_id=? AND season=? AND episode=?`,
		mediaType, tmdbID, season, episode).Scan(&n)
	return n > 0
}

// countWantedSeason returns how many episodes of a season are already stored.
func countWantedSeason(tmdbID int64, season int) int {
	var n int
	db.QueryRow(`SELECT COUNT(*) FROM wanted_items
		WHERE media_type='tv' AND tmdb_id=? AND season=?`, tmdbID, season).Scan(&n)
	return n
}
