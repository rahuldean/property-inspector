package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	_ "github.com/lib/pq"
)

const (
	logQueueSize     = 512
	logBatchSize     = 50
	logFlushInterval = 2 * time.Second

	createTableSQL = `CREATE TABLE IF NOT EXISTS inspections (
		id               TEXT PRIMARY KEY,
		room_name        TEXT,
		floor_unit       TEXT,
		endpoint         TEXT NOT NULL,
		model_used       TEXT,
		overall_condition TEXT,
		before_issue_count INTEGER,
		after_issue_count  INTEGER,
		response_time_ms   BIGINT NOT NULL,
		error              BOOLEAN NOT NULL DEFAULT FALSE,
		inspected_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
		created_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`

	insertSQL = `INSERT INTO inspections
		(id, room_name, floor_unit, endpoint, model_used, overall_condition,
		 before_issue_count, after_issue_count, response_time_ms, error, inspected_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (id) DO NOTHING`
)

type inspectionRow struct {
	ID               string
	RoomName         string
	FloorUnit        string
	Endpoint         string
	ModelUsed        string
	OverallCondition string
	BeforeIssueCount *int64
	AfterIssueCount  *int64
	ResponseTimeMs   int64
	Error            bool
	InspectedAt      time.Time
}

// DBLogger batches inspection rows into PostgreSQL on a bounded background
// worker so HTTP handlers never block or spawn unbounded goroutines.
type DBLogger struct {
	db *sql.DB
	ch chan inspectionRow
	wg sync.WaitGroup
}

func newDBLogger(ctx context.Context, databaseURL string) (*DBLogger, error) {
	db, err := sql.Open("postgres", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting to database: %w", err)
	}

	if _, err := db.ExecContext(ctx, createTableSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating inspections table: %w", err)
	}

	l := &DBLogger{
		db: db,
		ch: make(chan inspectionRow, logQueueSize),
	}
	l.wg.Add(1)
	go l.run()
	return l, nil
}

// LogAsync enqueues a row for batched insertion without blocking the caller.
func (l *DBLogger) LogAsync(row inspectionRow) {
	select {
	case l.ch <- row:
	default:
		log.Printf("db logger queue full (%d), dropping inspection row %s", logQueueSize, row.ID)
	}
}

func (l *DBLogger) run() {
	defer l.wg.Done()
	ticker := time.NewTicker(logFlushInterval)
	defer ticker.Stop()

	batch := make([]inspectionRow, 0, logBatchSize)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		tx, err := l.db.BeginTx(ctx, nil)
		if err != nil {
			log.Printf("db logger: begin tx failed (%d rows): %v", len(batch), err)
			batch = batch[:0]
			return
		}
		stmt, err := tx.PrepareContext(ctx, insertSQL)
		if err != nil {
			log.Printf("db logger: prepare failed: %v", err)
			tx.Rollback()
			batch = batch[:0]
			return
		}
		for _, row := range batch {
			_, err := stmt.ExecContext(ctx,
				row.ID, row.RoomName, row.FloorUnit, row.Endpoint,
				row.ModelUsed, row.OverallCondition,
				row.BeforeIssueCount, row.AfterIssueCount,
				row.ResponseTimeMs, row.Error, row.InspectedAt,
			)
			if err != nil {
				log.Printf("db logger: insert failed for %s: %v", row.ID, err)
			}
		}
		stmt.Close()
		if err := tx.Commit(); err != nil {
			log.Printf("db logger: commit failed (%d rows): %v", len(batch), err)
		}
		batch = batch[:0]
	}

	for {
		select {
		case row, ok := <-l.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, row)
			if len(batch) >= logBatchSize {
				flush()
			}
		case <-ticker.C:
			flush()
		}
	}
}

// Close flushes queued rows and closes the database connection.
func (l *DBLogger) Close(ctx context.Context) error {
	close(l.ch)
	done := make(chan struct{})
	go func() {
		l.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("db logger flush timed out: %v", ctx.Err())
	}
	return l.db.Close()
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant bits
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func int64Ptr(v int64) *int64 { return &v }
