package usage

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go-llm-proxy/internal/config"

	_ "modernc.org/sqlite"
)

// UsageLogger records per-request metrics to a SQLite database.
// All methods are safe for concurrent use.
type UsageLogger struct {
	db           *sql.DB
	readDB       *sql.DB
	records      chan UsageRecord
	queueMu      sync.RWMutex
	closed       bool
	worker       sync.WaitGroup
	closeOnce    sync.Once
	closeErr     error
	rollupReady  atomic.Bool
	backfillDone chan struct{} // closed once initial rollup backfill completes (or if none needed)
}

const (
	usageQueueSize    = 1024
	backfillBatchSize = 50000
)

// UsageRecord holds the metrics for a single proxied request.
type UsageRecord struct {
	Timestamp     time.Time
	KeyHash       string // first 16 hex chars of SHA-256(key)
	KeyName       string
	Model         string
	AliasFrom     string // requested alias, empty when the canonical name was used
	Backend       string // backend URL that served the request (empty pre-pools)
	Endpoint      string
	StatusCode    int
	RequestBytes  int64
	ResponseBytes int64
	InputTokens   int
	OutputTokens  int
	TotalTokens   int
	DurationMS    int64
}

const schema = `
CREATE TABLE IF NOT EXISTS usage (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp     TEXT    NOT NULL,
	key_hash      TEXT    NOT NULL,
	key_name      TEXT    NOT NULL DEFAULT '',
	model         TEXT    NOT NULL,
	alias_from    TEXT    NOT NULL DEFAULT '',
	backend       TEXT    NOT NULL DEFAULT '',
	endpoint      TEXT    NOT NULL DEFAULT '',
	status_code   INTEGER NOT NULL DEFAULT 0,
	request_bytes INTEGER NOT NULL DEFAULT 0,
	response_bytes INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens  INTEGER NOT NULL DEFAULT 0,
	duration_ms   INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_usage_timestamp ON usage(timestamp);
CREATE INDEX IF NOT EXISTS idx_usage_key_hash  ON usage(key_hash);
CREATE INDEX IF NOT EXISTS idx_usage_model     ON usage(model);
CREATE INDEX IF NOT EXISTS idx_usage_ts_key    ON usage(timestamp, key_hash, total_tokens);

CREATE TABLE IF NOT EXISTS usage_daily_rollup (
	day             TEXT    NOT NULL,
	key_hash        TEXT    NOT NULL,
	model           TEXT    NOT NULL,
	backend         TEXT    NOT NULL DEFAULT '',
	key_name        TEXT    NOT NULL DEFAULT '',
	requests        INTEGER NOT NULL DEFAULT 0,
	errors          INTEGER NOT NULL DEFAULT 0,
	input_tokens    INTEGER NOT NULL DEFAULT 0,
	output_tokens   INTEGER NOT NULL DEFAULT 0,
	total_tokens    INTEGER NOT NULL DEFAULT 0,
	duration_ms_sum INTEGER NOT NULL DEFAULT 0,
	last_seen       TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (day, key_hash, model, backend)
);

CREATE TABLE IF NOT EXISTS usage_rollup_meta (
	id            INTEGER PRIMARY KEY CHECK (id = 1),
	cutoff_id     INTEGER NOT NULL DEFAULT 0,
	backfill_id   INTEGER NOT NULL DEFAULT 0,
	backfill_done INTEGER NOT NULL DEFAULT 0
);
`

const rollupTriggerSQL = `
CREATE TRIGGER IF NOT EXISTS trg_usage_after_insert
AFTER INSERT ON usage
BEGIN
	INSERT INTO usage_daily_rollup (
		day, key_hash, model, backend, key_name,
		requests, errors, input_tokens, output_tokens, total_tokens,
		duration_ms_sum, last_seen
	) VALUES (
		substr(NEW.timestamp, 1, 10),
		NEW.key_hash,
		NEW.model,
		NEW.backend,
		NEW.key_name,
		1,
		CASE WHEN NEW.status_code >= 400 THEN 1 ELSE 0 END,
		NEW.input_tokens,
		NEW.output_tokens,
		NEW.total_tokens,
		NEW.duration_ms,
		NEW.timestamp
	)
	ON CONFLICT(day, key_hash, model, backend) DO UPDATE SET
		key_name = CASE WHEN excluded.key_name != '' THEN excluded.key_name ELSE usage_daily_rollup.key_name END,
		requests = usage_daily_rollup.requests + 1,
		errors = usage_daily_rollup.errors + excluded.errors,
		input_tokens = usage_daily_rollup.input_tokens + excluded.input_tokens,
		output_tokens = usage_daily_rollup.output_tokens + excluded.output_tokens,
		total_tokens = usage_daily_rollup.total_tokens + excluded.total_tokens,
		duration_ms_sum = usage_daily_rollup.duration_ms_sum + excluded.duration_ms_sum,
		last_seen = CASE WHEN excluded.last_seen > usage_daily_rollup.last_seen THEN excluded.last_seen ELSE usage_daily_rollup.last_seen END;
END;
`

func sqliteWriteDSN(dbPath string) string {
	return dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-16000)"
}

func sqliteReadDSN(dbPath string) string {
	return dbPath + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-16000)"
}

// NewUsageLogger opens (or creates) the SQLite database at the given path.
func NewUsageLogger(dbPath string) (*UsageLogger, error) {
	db, err := sql.Open("sqlite", sqliteWriteDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("opening usage db: %w", err)
	}
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating usage schema: %w", err)
	}

	// Migration for databases created before the backend column existed.
	// SQLite has no ADD COLUMN IF NOT EXISTS; a duplicate-column error means
	// the migration already ran.
	if _, err := db.Exec(`ALTER TABLE usage ADD COLUMN backend TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrating usage schema: %w", err)
	}
	if _, err := db.Exec(`ALTER TABLE usage ADD COLUMN alias_from TEXT NOT NULL DEFAULT ''`); err != nil &&
		!strings.Contains(err.Error(), "duplicate column") {
		db.Close()
		return nil, fmt.Errorf("migrating usage alias column: %w", err)
	}

	rollupReady, err := initRollupState(db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initializing usage rollup: %w", err)
	}

	readDB, err := sql.Open("sqlite", sqliteReadDSN(dbPath))
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("opening usage read db: %w", err)
	}
	readDB.SetMaxOpenConns(4)

	ul := &UsageLogger{
		db:           db,
		readDB:       readDB,
		records:      make(chan UsageRecord, usageQueueSize),
		backfillDone: make(chan struct{}),
	}
	if rollupReady {
		ul.rollupReady.Store(true)
		close(ul.backfillDone)
	}
	ul.worker.Add(1)
	go ul.runWriter()
	return ul, nil
}

// initRollupState ensures the rollup trigger and metadata row exist inside a
// single transaction so the cutoff_id cleanly separates historical rows (to be
// backfilled in chunks) from new inserts (maintained live by the trigger).
func initRollupState(db *sql.DB) (ready bool, err error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var done int
	err = tx.QueryRow(`SELECT backfill_done FROM usage_rollup_meta WHERE id = 1`).Scan(&done)
	if err == sql.ErrNoRows {
		var maxID int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM usage`).Scan(&maxID); err != nil {
			return false, err
		}
		if maxID == 0 {
			done = 1
		}
		if _, err := tx.Exec(
			`INSERT INTO usage_rollup_meta (id, cutoff_id, backfill_id, backfill_done) VALUES (1, ?, 0, ?)`,
			maxID, done,
		); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	}

	if _, err := tx.Exec(rollupTriggerSQL); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return done == 1, nil
}

// Log queues a usage entry for the logger's single writer goroutine. The
// buffered queue keeps the request path non-blocking under normal load and
// applies backpressure instead of spawning an unbounded number of goroutines
// if SQLite falls behind. Calls racing with Close are either accepted and
// drained or safely ignored after the queue has closed.
func (ul *UsageLogger) Log(rec UsageRecord) {
	ul.queueMu.RLock()
	defer ul.queueMu.RUnlock()
	if ul.closed {
		return
	}
	ul.records <- rec
}

func (ul *UsageLogger) runWriter() {
	defer ul.worker.Done()
	backfillPending := !ul.rollupReady.Load()
	for {
		if backfillPending {
			// Always drain queued live records before running a backfill chunk so
			// live requests never stall behind historical aggregation.
			drained := false
			for !drained {
				select {
				case rec, ok := <-ul.records:
					if !ok {
						return
					}
					ul.write(rec)
				default:
					drained = true
				}
			}
			more, err := ul.runBackfillChunk()
			if err != nil {
				slog.Error("usage daily rollup backfill failed", "error", err)
				backfillPending = false
			} else if !more {
				backfillPending = false
				ul.rollupReady.Store(true)
				close(ul.backfillDone)
			}
			continue
		}
		rec, ok := <-ul.records
		if !ok {
			return
		}
		ul.write(rec)
	}
}

func (ul *UsageLogger) runBackfillChunk() (more bool, err error) {
	tx, err := ul.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var cutoffID, backfillID int64
	var done int
	if err := tx.QueryRow(`SELECT cutoff_id, backfill_id, backfill_done FROM usage_rollup_meta WHERE id = 1`).
		Scan(&cutoffID, &backfillID, &done); err != nil {
		return false, err
	}
	if done == 1 || backfillID >= cutoffID {
		if done == 0 {
			if _, err := tx.Exec(`UPDATE usage_rollup_meta SET backfill_done = 1 WHERE id = 1`); err != nil {
				return false, err
			}
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return false, nil
	}

	nextID := backfillID + backfillBatchSize
	if nextID > cutoffID {
		nextID = cutoffID
	}

	if _, err := tx.Exec(`
		INSERT INTO usage_daily_rollup (
			day, key_hash, model, backend, key_name,
			requests, errors, input_tokens, output_tokens, total_tokens,
			duration_ms_sum, last_seen
		)
		SELECT
			substr(timestamp, 1, 10),
			key_hash,
			model,
			backend,
			COALESCE(MAX(CASE WHEN key_name != '' THEN key_name END), ''),
			COUNT(*),
			SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END),
			SUM(input_tokens),
			SUM(output_tokens),
			SUM(total_tokens),
			SUM(duration_ms),
			MAX(timestamp)
		FROM usage
		WHERE id > ? AND id <= ?
		GROUP BY substr(timestamp, 1, 10), key_hash, model, backend
		ON CONFLICT(day, key_hash, model, backend) DO UPDATE SET
			key_name = CASE WHEN excluded.last_seen >= usage_daily_rollup.last_seen AND excluded.key_name != '' THEN excluded.key_name ELSE usage_daily_rollup.key_name END,
			requests = usage_daily_rollup.requests + excluded.requests,
			errors = usage_daily_rollup.errors + excluded.errors,
			input_tokens = usage_daily_rollup.input_tokens + excluded.input_tokens,
			output_tokens = usage_daily_rollup.output_tokens + excluded.output_tokens,
			total_tokens = usage_daily_rollup.total_tokens + excluded.total_tokens,
			duration_ms_sum = usage_daily_rollup.duration_ms_sum + excluded.duration_ms_sum,
			last_seen = CASE WHEN excluded.last_seen > usage_daily_rollup.last_seen THEN excluded.last_seen ELSE usage_daily_rollup.last_seen END
	`, backfillID, nextID); err != nil {
		return false, err
	}

	finished := nextID >= cutoffID
	doneVal := 0
	if finished {
		doneVal = 1
	}
	if _, err := tx.Exec(`UPDATE usage_rollup_meta SET backfill_id = ?, backfill_done = ? WHERE id = 1`, nextID, doneVal); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if finished {
		slog.Info("usage daily rollup backfill complete", "rows", cutoffID)
	}
	return !finished, nil
}

func (ul *UsageLogger) write(rec UsageRecord) {
	_, err := ul.db.Exec(`
		INSERT INTO usage (timestamp, key_hash, key_name, model, alias_from, backend, endpoint,
			status_code, request_bytes, response_bytes,
			input_tokens, output_tokens, total_tokens, duration_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.Timestamp.UTC().Format(time.RFC3339),
		rec.KeyHash,
		rec.KeyName,
		rec.Model,
		rec.AliasFrom,
		rec.Backend,
		rec.Endpoint,
		rec.StatusCode,
		rec.RequestBytes,
		rec.ResponseBytes,
		rec.InputTokens,
		rec.OutputTokens,
		rec.TotalTokens,
		rec.DurationMS,
	)
	if err != nil {
		slog.Error("failed to log usage", "error", err)
	}
}

// Close stops accepting records, drains every record already queued, and then
// closes the underlying databases. It is safe to call more than once.
func (ul *UsageLogger) Close() error {
	ul.closeOnce.Do(func() {
		ul.queueMu.Lock()
		ul.closed = true
		close(ul.records)
		ul.queueMu.Unlock()

		ul.worker.Wait()
		err1 := ul.readDB.Close()
		err2 := ul.db.Close()
		if err2 != nil {
			ul.closeErr = err2
		} else {
			ul.closeErr = err1
		}
	})
	return ul.closeErr
}

type DashboardData struct {
	Totals      DashboardTotals `json:"totals"`
	Daily       []DailyRow      `json:"daily"`
	DailyModels []DailyModelRow `json:"daily_models"`
	Users       []UserRow       `json:"users"`
	Models      []ModelRow      `json:"models"`
	Backends    []BackendRow    `json:"backends"`
}

type DashboardTotals struct {
	Requests    int     `json:"requests"`
	TotalTokens int64   `json:"total_tokens"`
	Users       int     `json:"users"`
	ErrorRate   float64 `json:"error_rate"`
}

type DailyRow struct {
	Date        string `json:"date"`
	Requests    int    `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
	Errors      int    `json:"errors"`
}

type DailyModelRow struct {
	Date        string `json:"date"`
	Model       string `json:"model"`
	Requests    int    `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
}

type UserRow struct {
	Name        string `json:"name"`
	KeyHash     string `json:"key_hash"`
	Requests    int    `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
	ActiveDays  int    `json:"active_days"`
	LastSeen    string `json:"last_seen"`
}

type ModelRow struct {
	Model       string  `json:"model"`
	Requests    int     `json:"requests"`
	Users       int     `json:"users"`
	TotalTokens int64   `json:"total_tokens"`
	AvgLatency  float64 `json:"avg_latency_ms"`
	Errors      int     `json:"errors"`
}

// BackendRow aggregates usage per (model, backend URL) — the load-balancer's
// distribution view. Rows exist only for records written after the backend
// column was introduced.
type BackendRow struct {
	Model       string  `json:"model"`
	Backend     string  `json:"backend"`
	Requests    int     `json:"requests"`
	TotalTokens int64   `json:"total_tokens"`
	AvgLatency  float64 `json:"avg_latency_ms"`
	Errors      int     `json:"errors"`
}

func (ul *UsageLogger) QueryDashboardData(days int) (*DashboardData, error) {
	if days <= 0 {
		days = 30
	}
	if ul.rollupReady.Load() {
		return ul.queryDashboardFromRollup(days)
	}
	return ul.queryDashboardFromRaw(days)
}

func (ul *UsageLogger) queryDashboardFromRollup(days int) (*DashboardData, error) {
	cutoffDay := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	rows, err := ul.readDB.Query(`
		SELECT day, key_hash, model, backend, key_name,
			requests, errors, total_tokens, duration_ms_sum, last_seen
		FROM usage_daily_rollup
		WHERE day >= ?
	`, cutoffDay)
	if err != nil {
		return nil, fmt.Errorf("rollup dashboard query: %w", err)
	}
	defer rows.Close()

	type userAgg struct {
		name        string
		keyHash     string
		requests    int
		totalTokens int64
		days        map[string]struct{}
		lastSeen    string
	}
	type modelAgg struct {
		model       string
		requests    int
		users       map[string]struct{}
		totalTokens int64
		durSum      int64
		errors      int
	}
	type backendKey struct{ model, backend string }
	type backendAgg struct {
		model       string
		backend     string
		requests    int
		totalTokens int64
		durSum      int64
		errors      int
	}
	type dmKey struct{ day, model string }

	var totalReqs, totalErrs int
	var totalTokens int64
	allUsers := make(map[string]struct{})
	dailyMap := make(map[string]*DailyRow)
	userMap := make(map[string]*userAgg)
	modelMap := make(map[string]*modelAgg)
	backendMap := make(map[backendKey]*backendAgg)
	dmMap := make(map[dmKey]*DailyModelRow)

	for rows.Next() {
		var day, keyHash, model, backend, keyName, lastSeen string
		var reqs, errs int
		var tokens, durSum int64
		if err := rows.Scan(&day, &keyHash, &model, &backend, &keyName, &reqs, &errs, &tokens, &durSum, &lastSeen); err != nil {
			continue
		}
		totalReqs += reqs
		totalErrs += errs
		totalTokens += tokens
		allUsers[keyHash] = struct{}{}

		dr := dailyMap[day]
		if dr == nil {
			dr = &DailyRow{Date: day}
			dailyMap[day] = dr
		}
		dr.Requests += reqs
		dr.TotalTokens += tokens
		dr.Errors += errs

		ua := userMap[keyHash]
		if ua == nil {
			ua = &userAgg{keyHash: keyHash, days: make(map[string]struct{})}
			userMap[keyHash] = ua
		}
		ua.requests += reqs
		ua.totalTokens += tokens
		ua.days[day] = struct{}{}
		if lastSeen >= ua.lastSeen {
			ua.lastSeen = lastSeen
			if keyName != "" {
				ua.name = keyName
			}
		} else if ua.name == "" && keyName != "" {
			ua.name = keyName
		}

		ma := modelMap[model]
		if ma == nil {
			ma = &modelAgg{model: model, users: make(map[string]struct{})}
			modelMap[model] = ma
		}
		ma.requests += reqs
		ma.totalTokens += tokens
		ma.durSum += durSum
		ma.errors += errs
		ma.users[keyHash] = struct{}{}

		if backend != "" {
			bk := backendKey{model: model, backend: backend}
			ba := backendMap[bk]
			if ba == nil {
				ba = &backendAgg{model: model, backend: backend}
				backendMap[bk] = ba
			}
			ba.requests += reqs
			ba.totalTokens += tokens
			ba.durSum += durSum
			ba.errors += errs
		}

		dmk := dmKey{day: day, model: model}
		dm := dmMap[dmk]
		if dm == nil {
			dm = &DailyModelRow{Date: day, Model: model}
			dmMap[dmk] = dm
		}
		dm.Requests += reqs
		dm.TotalTokens += tokens
	}

	var data DashboardData
	data.Totals.Requests = totalReqs
	data.Totals.TotalTokens = totalTokens
	data.Totals.Users = len(allUsers)
	if totalReqs > 0 {
		data.Totals.ErrorRate = 100.0 * float64(totalErrs) / float64(totalReqs)
	}

	for _, dr := range dailyMap {
		data.Daily = append(data.Daily, *dr)
	}
	sort.Slice(data.Daily, func(i, j int) bool { return data.Daily[i].Date < data.Daily[j].Date })

	for _, ua := range userMap {
		name := ua.name
		if name == "" {
			name = "(unnamed)"
		}
		kh := ua.keyHash
		if len(kh) > 8 {
			kh = kh[:8]
		}
		ls := ua.lastSeen
		if len(ls) >= 10 {
			ls = ls[:10]
		}
		data.Users = append(data.Users, UserRow{
			Name:        name,
			KeyHash:     kh,
			Requests:    ua.requests,
			TotalTokens: ua.totalTokens,
			ActiveDays:  len(ua.days),
			LastSeen:    ls,
		})
	}
	sort.Slice(data.Users, func(i, j int) bool {
		if data.Users[i].TotalTokens != data.Users[j].TotalTokens {
			return data.Users[i].TotalTokens > data.Users[j].TotalTokens
		}
		return data.Users[i].Requests > data.Users[j].Requests
	})

	for _, ma := range modelMap {
		var avg float64
		if ma.requests > 0 {
			avg = float64(ma.durSum) / float64(ma.requests)
		}
		data.Models = append(data.Models, ModelRow{
			Model:       ma.model,
			Requests:    ma.requests,
			Users:       len(ma.users),
			TotalTokens: ma.totalTokens,
			AvgLatency:  avg,
			Errors:      ma.errors,
		})
	}
	sort.Slice(data.Models, func(i, j int) bool {
		if data.Models[i].TotalTokens != data.Models[j].TotalTokens {
			return data.Models[i].TotalTokens > data.Models[j].TotalTokens
		}
		return data.Models[i].Requests > data.Models[j].Requests
	})

	for _, ba := range backendMap {
		var avg float64
		if ba.requests > 0 {
			avg = float64(ba.durSum) / float64(ba.requests)
		}
		data.Backends = append(data.Backends, BackendRow{
			Model:       ba.model,
			Backend:     ba.backend,
			Requests:    ba.requests,
			TotalTokens: ba.totalTokens,
			AvgLatency:  avg,
			Errors:      ba.errors,
		})
	}
	sort.Slice(data.Backends, func(i, j int) bool {
		if data.Backends[i].Model != data.Backends[j].Model {
			return data.Backends[i].Model < data.Backends[j].Model
		}
		return data.Backends[i].TotalTokens > data.Backends[j].TotalTokens
	})

	for _, dm := range dmMap {
		data.DailyModels = append(data.DailyModels, *dm)
	}
	sort.Slice(data.DailyModels, func(i, j int) bool {
		if data.DailyModels[i].Date != data.DailyModels[j].Date {
			return data.DailyModels[i].Date < data.DailyModels[j].Date
		}
		return data.DailyModels[i].Model < data.DailyModels[j].Model
	})

	return &data, nil
}

func (ul *UsageLogger) queryDashboardFromRaw(days int) (*DashboardData, error) {
	periodArg := fmt.Sprintf("-%d days", days)

	var data DashboardData

	err := ul.readDB.QueryRow(`
		SELECT
			COUNT(*),
			COALESCE(SUM(total_tokens), 0),
			COUNT(DISTINCT key_hash),
			CAST(COALESCE(100.0 * SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END) / NULLIF(COUNT(*), 0), 0) AS REAL)
		FROM usage
		WHERE timestamp >= date('now', ?)
	`, periodArg).Scan(&data.Totals.Requests, &data.Totals.TotalTokens, &data.Totals.Users, &data.Totals.ErrorRate)
	if err != nil {
		return nil, fmt.Errorf("totals query: %w", err)
	}

	rows, err := ul.readDB.Query(`
		SELECT
			date(timestamp) AS day,
			COUNT(*)        AS requests,
			COALESCE(SUM(total_tokens), 0),
			SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END) AS errors
		FROM usage
		WHERE timestamp >= date('now', ?)
		GROUP BY day
		ORDER BY day
	`, periodArg)
	if err != nil {
		return nil, fmt.Errorf("daily query: %w", err)
	}
	for rows.Next() {
		var r DailyRow
		if err := rows.Scan(&r.Date, &r.Requests, &r.TotalTokens, &r.Errors); err != nil {
			continue
		}
		data.Daily = append(data.Daily, r)
	}
	rows.Close()

	userRows, err := ul.readDB.Query(`
		SELECT
			key_name,
			key_hash,
			COUNT(*)        AS requests,
			COALESCE(SUM(total_tokens), 0) AS sum_tokens,
			COUNT(DISTINCT date(timestamp)) AS active_days,
			MAX(timestamp)  AS last_seen
		FROM usage INDEXED BY idx_usage_ts_key
		WHERE timestamp >= date('now', ?)
		GROUP BY key_hash
		ORDER BY sum_tokens DESC, requests DESC
	`, periodArg)
	if err != nil {
		return nil, fmt.Errorf("users query: %w", err)
	}
	for userRows.Next() {
		var r UserRow
		var lastSeen string
		if err := userRows.Scan(&r.Name, &r.KeyHash, &r.Requests, &r.TotalTokens, &r.ActiveDays, &lastSeen); err != nil {
			continue
		}
		if r.Name == "" {
			r.Name = "(unnamed)"
		}
		if len(r.KeyHash) > 8 {
			r.KeyHash = r.KeyHash[:8]
		}
		if len(lastSeen) >= 10 {
			r.LastSeen = lastSeen[:10]
		} else {
			r.LastSeen = lastSeen
		}
		data.Users = append(data.Users, r)
	}
	userRows.Close()

	modelRows, err := ul.readDB.Query(`
		SELECT
			model,
			COUNT(*)        AS requests,
			COUNT(DISTINCT key_hash) AS unique_users,
			COALESCE(SUM(total_tokens), 0) AS sum_tokens,
			CAST(AVG(duration_ms) AS REAL) AS avg_duration_ms,
			SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END) AS errors
		FROM usage
		WHERE timestamp >= date('now', ?)
		GROUP BY model
		ORDER BY sum_tokens DESC, requests DESC
	`, periodArg)
	if err != nil {
		return nil, fmt.Errorf("models query: %w", err)
	}
	for modelRows.Next() {
		var r ModelRow
		if err := modelRows.Scan(&r.Model, &r.Requests, &r.Users, &r.TotalTokens, &r.AvgLatency, &r.Errors); err != nil {
			continue
		}
		data.Models = append(data.Models, r)
	}
	modelRows.Close()

	backendRows, err := ul.readDB.Query(`
		SELECT
			model,
			backend,
			COUNT(*)        AS requests,
			COALESCE(SUM(total_tokens), 0) AS sum_tokens,
			CAST(AVG(duration_ms) AS REAL) AS avg_duration_ms,
			SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END) AS errors
		FROM usage
		WHERE timestamp >= date('now', ?) AND backend != ''
		GROUP BY model, backend
		ORDER BY model, sum_tokens DESC
	`, periodArg)
	if err != nil {
		return nil, fmt.Errorf("backends query: %w", err)
	}
	for backendRows.Next() {
		var r BackendRow
		if err := backendRows.Scan(&r.Model, &r.Backend, &r.Requests, &r.TotalTokens, &r.AvgLatency, &r.Errors); err != nil {
			continue
		}
		data.Backends = append(data.Backends, r)
	}
	backendRows.Close()

	dailyModelRows, err := ul.readDB.Query(`
		SELECT
			date(timestamp) AS day,
			model,
			COUNT(*)        AS requests,
			COALESCE(SUM(total_tokens), 0)
		FROM usage
		WHERE timestamp >= date('now', ?)
		GROUP BY day, model
		ORDER BY day, model
	`, periodArg)
	if err != nil {
		return nil, fmt.Errorf("daily models query: %w", err)
	}
	for dailyModelRows.Next() {
		var r DailyModelRow
		if err := dailyModelRows.Scan(&r.Date, &r.Model, &r.Requests, &r.TotalTokens); err != nil {
			continue
		}
		data.DailyModels = append(data.DailyModels, r)
	}
	dailyModelRows.Close()

	return &data, nil
}

// KeyActivity summarizes recent traffic for one API key.
type KeyActivity struct {
	Requests    int    `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
	LastSeen    string `json:"last_seen"` // YYYY-MM-DD
}

// QueryKeyActivity returns per-key activity for the trailing window, keyed by
// key hash. The admin Users page joins this against the configured keys so
// stale keys are distinguishable from active ones.
func (ul *UsageLogger) QueryKeyActivity(days int) (map[string]KeyActivity, error) {
	if days <= 0 {
		days = 30
	}
	var rows *sql.Rows
	var err error
	if ul.rollupReady.Load() {
		cutoffDay := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
		rows, err = ul.readDB.Query(`
			SELECT key_hash, COALESCE(SUM(requests), 0), COALESCE(SUM(total_tokens), 0), MAX(last_seen)
			FROM usage_daily_rollup
			WHERE day >= ?
			GROUP BY key_hash
		`, cutoffDay)
	} else {
		rows, err = ul.readDB.Query(`
			SELECT key_hash, COUNT(*), COALESCE(SUM(total_tokens), 0), MAX(timestamp)
			FROM usage INDEXED BY idx_usage_ts_key
			WHERE timestamp >= date('now', ?)
			GROUP BY key_hash
		`, fmt.Sprintf("-%d days", days))
	}
	if err != nil {
		return nil, fmt.Errorf("key activity query: %w", err)
	}
	defer rows.Close()
	out := make(map[string]KeyActivity)
	for rows.Next() {
		var hash, lastSeen string
		var a KeyActivity
		if err := rows.Scan(&hash, &a.Requests, &a.TotalTokens, &lastSeen); err != nil {
			continue
		}
		if len(lastSeen) >= 10 {
			a.LastSeen = lastSeen[:10]
		} else {
			a.LastSeen = lastSeen
		}
		out[hash] = a
	}
	return out, nil
}

// HashKey returns the first 16 hex characters of the SHA-256 hash of a key.
// This is enough to uniquely identify keys without leaking the secret.
func HashKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:8])
}

// --- Token extraction from upstream responses ---

// TokenUsage holds token counts extracted from an upstream response.
type TokenUsage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
}

// ExtractTokenUsage attempts to extract token counts from a response body.
// It handles both OpenAI and Anthropic response formats, as well as SSE
// streaming responses from both providers.
func ExtractTokenUsage(responseBody []byte, backendType string, isStreaming bool) TokenUsage {
	if isStreaming {
		return extractTokensFromSSE(responseBody, backendType)
	}
	return extractTokensFromJSON(responseBody, backendType)
}

// extractTokensFromJSON handles non-streaming responses.
func extractTokensFromJSON(body []byte, backendType string) TokenUsage {
	if backendType == config.BackendAnthropic {
		return extractAnthropicTokens(body)
	}
	return extractOpenAITokens(body)
}

// extractOpenAITokens parses the "usage" object from an OpenAI-format
// response: Chat Completions and embeddings name the counts
//
//	{"usage": {"prompt_tokens": N, "completion_tokens": N, "total_tokens": N}}
//
// while Responses-style endpoints (such as /v1/decisions, whose usage may
// carry no total) name them input_tokens / output_tokens.
func extractOpenAITokens(body []byte) TokenUsage {
	var resp struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			InputTokens      int `json:"input_tokens"`
			OutputTokens     int `json:"output_tokens"`
			TotalTokens      int `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return TokenUsage{}
	}
	u := resp.Usage
	if u.PromptTokens == 0 && u.CompletionTokens == 0 && (u.InputTokens != 0 || u.OutputTokens != 0) {
		total := u.TotalTokens
		if total == 0 {
			total = u.InputTokens + u.OutputTokens
		}
		return TokenUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: total}
	}
	return TokenUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
	}
}

// extractAnthropicTokens parses the "usage" object from an Anthropic-format response.
//
//	{"usage": {"input_tokens": N, "output_tokens": N, "cache_creation_input_tokens": N, "cache_read_input_tokens": N}}
func extractAnthropicTokens(body []byte) TokenUsage {
	var resp struct {
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return TokenUsage{}
	}
	total := resp.Usage.InputTokens + resp.Usage.OutputTokens +
		resp.Usage.CacheCreationInputTokens + resp.Usage.CacheReadInputTokens
	return TokenUsage{
		InputTokens:  resp.Usage.InputTokens + resp.Usage.CacheCreationInputTokens + resp.Usage.CacheReadInputTokens,
		OutputTokens: resp.Usage.OutputTokens,
		TotalTokens:  total,
	}
}

// extractTokensFromSSE scans SSE data lines for token usage information.
// OpenAI puts usage in the final chunk; Anthropic sends it in message_delta
// and message_start events.
func extractTokensFromSSE(body []byte, backendType string) TokenUsage {
	if backendType == config.BackendAnthropic {
		return extractAnthropicSSETokens(body)
	}
	return extractOpenAISSETokens(body)
}

// extractOpenAISSETokens scans for the usage object in the final SSE chunk.
// OpenAI sends: data: {"usage":{"prompt_tokens":N,...},"choices":[]}
func extractOpenAISSETokens(body []byte) TokenUsage {
	var best TokenUsage
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 256*1024), 256*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := line[6:]
		if data == "[DONE]" {
			continue
		}
		u := extractOpenAITokens([]byte(data))
		if u.TotalTokens > 0 {
			best = u
		}
	}
	return best
}

// extractAnthropicSSETokens scans Anthropic SSE events for token usage.
// message_start contains input_tokens; message_delta contains output_tokens.
func extractAnthropicSSETokens(body []byte) TokenUsage {
	var usage TokenUsage
	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 256*1024), 256*1024)

	var currentEvent string
	for scanner.Scan() {
		line := scanner.Text()

		if strings.HasPrefix(line, "event: ") {
			currentEvent = strings.TrimSpace(line[7:])
			continue
		}

		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := []byte(line[6:])

		switch currentEvent {
		case "message_start":
			// {"type":"message_start","message":{"usage":{"input_tokens":N}}}
			var msg struct {
				Message struct {
					Usage struct {
						InputTokens              int `json:"input_tokens"`
						CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
						CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(data, &msg) == nil {
				usage.InputTokens = msg.Message.Usage.InputTokens +
					msg.Message.Usage.CacheCreationInputTokens +
					msg.Message.Usage.CacheReadInputTokens
			}

		case "message_delta":
			// {"type":"message_delta","usage":{"output_tokens":N}}
			var msg struct {
				Usage struct {
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(data, &msg) == nil {
				usage.OutputTokens = msg.Usage.OutputTokens
			}
		}
	}

	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	return usage
}
