package usage

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUsageLoggerCloseDrainsQueuedRecords(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	ul, err := NewUsageLogger(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	const records = usageQueueSize + 250
	for i := 0; i < records; i++ {
		ul.Log(UsageRecord{
			Timestamp: time.Now(), Model: "canonical", AliasFrom: "reviewer", Endpoint: "/v1/test", StatusCode: 200,
		})
	}
	if err := ul.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", dbPath+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM usage").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != records {
		t.Fatalf("Close persisted %d records, want %d", got, records)
	}
	var model, aliasFrom string
	if err := db.QueryRow("SELECT model, alias_from FROM usage LIMIT 1").Scan(&model, &aliasFrom); err != nil {
		t.Fatal(err)
	}
	if model != "canonical" || aliasFrom != "reviewer" {
		t.Fatalf("stored model metadata = (%q, %q)", model, aliasFrom)
	}
}

func TestUsageLoggerConcurrentLogAndClose(t *testing.T) {
	ul, err := NewUsageLogger(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	var callers sync.WaitGroup
	for i := 0; i < 100; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			<-start
			ul.Log(UsageRecord{Timestamp: time.Now(), Model: "test"})
		}()
	}
	closed := make(chan error, 1)
	go func() {
		<-start
		closed <- ul.Close()
	}()
	close(start)
	callers.Wait()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}

	// Calls after shutdown are safe no-ops, and Close is idempotent.
	ul.Log(UsageRecord{Timestamp: time.Now(), Model: "after-close"})
	if err := ul.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractTokenUsageOpenAIShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want TokenUsage
	}{
		{"chat", `{"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`, TokenUsage{10, 5, 15}},
		{"embeddings", `{"usage":{"prompt_tokens":7,"total_tokens":7}}`, TokenUsage{7, 0, 7}},
		{"decisions", `{"answers":[],"usage":{"input_tokens":12,"input_tokens_details":{"cached_tokens":4}}}`, TokenUsage{12, 0, 12}},
		{"responses-style with total", `{"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`, TokenUsage{3, 2, 5}},
		{"no usage", `{"answers":[]}`, TokenUsage{}},
	}
	for _, c := range cases {
		if got := ExtractTokenUsage([]byte(c.body), "", false); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestUsageLoggerPragmasWALAndBusyTimeout(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	ul, err := NewUsageLogger(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ul.Close()

	var mode string
	if err := ul.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("write db journal_mode = %q, want wal", mode)
	}
	var timeout int
	if err := ul.db.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != 5000 {
		t.Fatalf("write db busy_timeout = %d, want 5000", timeout)
	}
	var readTimeout int
	if err := ul.readDB.QueryRow(`PRAGMA busy_timeout`).Scan(&readTimeout); err != nil {
		t.Fatal(err)
	}
	if readTimeout != 5000 {
		t.Fatalf("read db busy_timeout = %d, want 5000", readTimeout)
	}
}

func TestUsageRollupMatchesRawAndBackfillsLegacyDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Seed a legacy database with pre-existing rows (no rollup tables/trigger).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`
		CREATE TABLE usage (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp TEXT NOT NULL,
			key_hash TEXT NOT NULL,
			key_name TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			alias_from TEXT NOT NULL DEFAULT '',
			backend TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL DEFAULT '',
			status_code INTEGER NOT NULL DEFAULT 0,
			request_bytes INTEGER NOT NULL DEFAULT 0,
			response_bytes INTEGER NOT NULL DEFAULT 0,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0
		);
	`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	day1 := now.AddDate(0, 0, -2).Format(time.RFC3339)
	day2 := now.AddDate(0, 0, -1).Format(time.RFC3339)
	legacyRows := []struct {
		ts, kh, kn, model, backend string
		status, tok, dur           int
	}{
		{day1, "aaaa111122223333", "Alice", "glm-5", "http://b1", 200, 100, 50},
		{day1, "aaaa111122223333", "Alice", "glm-5", "http://b1", 500, 0, 150},
		{day2, "aaaa111122223333", "Alice", "deepseek", "http://b2", 200, 300, 200},
		{day2, "bbbb444455556666", "Bob", "glm-5", "http://b1", 200, 500, 100},
	}
	for _, r := range legacyRows {
		if _, err := rawDB.Exec(`
			INSERT INTO usage (timestamp, key_hash, key_name, model, backend, endpoint, status_code, total_tokens, duration_ms)
			VALUES (?, ?, ?, ?, ?, '/v1/chat/completions', ?, ?, ?)`,
			r.ts, r.kh, r.kn, r.model, r.backend, r.status, r.tok, r.dur); err != nil {
			t.Fatal(err)
		}
	}
	rawDB.Close()

	// Open with NewUsageLogger — triggers background backfill + live insert trigger.
	ul, err := NewUsageLogger(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ul.Close()

	// Also log a live record concurrently while backfill runs.
	ul.Log(UsageRecord{
		Timestamp:   now,
		KeyHash:     "bbbb444455556666",
		KeyName:     "Bob",
		Model:       "glm-5",
		Backend:     "http://b1",
		Endpoint:    "/v1/chat/completions",
		StatusCode:  200,
		TotalTokens: 250,
		DurationMS:  80,
	})

	select {
	case <-ul.backfillDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for rollup backfill")
	}

	// Flush live record by waiting for total requests == 5.
	deadline := time.Now().Add(2 * time.Second)
	for {
		d, err := ul.QueryDashboardData(30)
		if err != nil {
			t.Fatal(err)
		}
		if d.Totals.Requests == 5 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 5 total requests after backfill + live write, got %d", d.Totals.Requests)
		}
		time.Sleep(10 * time.Millisecond)
	}

	gotRollup, err := ul.queryDashboardFromRollup(30)
	if err != nil {
		t.Fatal(err)
	}
	gotRaw, err := ul.queryDashboardFromRaw(30)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotRollup, gotRaw) {
		t.Fatalf("rollup mismatch:\nrollup: %+v\nraw:    %+v", gotRollup, gotRaw)
	}

	act, err := ul.QueryKeyActivity(30)
	if err != nil {
		t.Fatal(err)
	}
	if act["aaaa111122223333"].Requests != 3 || act["aaaa111122223333"].TotalTokens != 400 {
		t.Fatalf("unexpected Alice activity: %+v", act["aaaa111122223333"])
	}
	if act["bbbb444455556666"].Requests != 2 || act["bbbb444455556666"].TotalTokens != 750 {
		t.Fatalf("unexpected Bob activity: %+v", act["bbbb444455556666"])
	}
}
