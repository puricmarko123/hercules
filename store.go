package main

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Reading is a single timeseries sample.
type Reading struct {
	ID       int64   `json:"id"`
	DeviceID string  `json:"device_id"`
	Metric   string  `json:"metric"`
	Value    float64 `json:"value"`
	// TS is unix milliseconds, server-stamped on ingest.
	TS int64 `json:"ts"`
}

// Downlink is the current pending downlink for a (device, path).
//
// v1 stores a single global row keyed by DeviceID="*", Path="/echo" — matching
// Anvil's behavior — but the schema already supports per-device rows and
// multiple paths so staged rollouts / OTA can grow in without touching the
// /read wire format.
type Downlink struct {
	DeviceID    string `json:"device_id"`
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	Payload     string `json:"payload"`
	UpdatedAt   int64  `json:"updated_at"`
}

const (
	// AllDevices is the wildcard device id for a downlink that applies to every
	// device. v1 uses only this row.
	AllDevices = "*"
	// DefaultDownlinkPath mirrors Anvil's hardcoded downlink path.
	DefaultDownlinkPath = "/echo"
	// DefaultDownlinkContentType mirrors Anvil's downlink part content type.
	DefaultDownlinkContentType = "application/octet-stream"
	// DefaultMetric is the single metric stored in v1.
	DefaultMetric = "temperature"
)

// Store is the SQLite-backed telemetry + downlink store.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS readings (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id TEXT    NOT NULL,
  metric    TEXT    NOT NULL DEFAULT 'temperature',
  value     REAL    NOT NULL,
  ts        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_readings_ts         ON readings(ts);
CREATE INDEX IF NOT EXISTS idx_readings_dev_metric ON readings(device_id, metric, ts);

CREATE TABLE IF NOT EXISTS downlink (
  device_id    TEXT NOT NULL DEFAULT '*',
  path         TEXT NOT NULL DEFAULT '/echo',
  content_type TEXT NOT NULL DEFAULT 'application/octet-stream',
  payload      BLOB NOT NULL,
  updated_at   INTEGER NOT NULL,
  PRIMARY KEY (device_id, path)
);
`

// OpenStore opens (and migrates) the SQLite database at path, seeding the
// default downlink row if none exists.
func OpenStore(path string) (*Store, error) {
	// _pragma busy_timeout avoids spurious "database is locked" under the
	// concurrent uplink/read load CDG generates.
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db}
	if err := s.seedDownlink(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// seedDownlink ensures the default global downlink row exists, mirroring Anvil's
// default of {"led": "off"}.
func (s *Store) seedDownlink() error {
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO downlink (device_id, path, content_type, payload, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		AllDevices, DefaultDownlinkPath, DefaultDownlinkContentType, `{"led": "off"}`, nowMillis(),
	)
	return err
}

// AddReading inserts a sample, server-stamping the timestamp.
func (s *Store) AddReading(deviceID, metric string, value float64) (Reading, error) {
	if metric == "" {
		metric = DefaultMetric
	}
	ts := nowMillis()
	res, err := s.db.Exec(
		`INSERT INTO readings (device_id, metric, value, ts) VALUES (?, ?, ?, ?)`,
		deviceID, metric, value, ts,
	)
	if err != nil {
		return Reading{}, err
	}
	id, _ := res.LastInsertId()
	return Reading{ID: id, DeviceID: deviceID, Metric: metric, Value: value, TS: ts}, nil
}

// RecentReadings returns up to limit readings, newest first, optionally filtered
// by metric and device.
func (s *Store) RecentReadings(metric, device string, limit int) ([]Reading, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	q := `SELECT id, device_id, metric, value, ts FROM readings WHERE 1=1`
	args := []any{}
	if metric != "" {
		q += ` AND metric = ?`
		args = append(args, metric)
	}
	if device != "" {
		q += ` AND device_id = ?`
		args = append(args, device)
	}
	q += ` ORDER BY ts DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Reading{}
	for rows.Next() {
		var r Reading
		if err := rows.Scan(&r.ID, &r.DeviceID, &r.Metric, &r.Value, &r.TS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DownlinksFor returns the downlink entries to deliver to deviceID: any
// device-specific rows plus the global ("*") rows. v1 yields just the one
// global row, but the query already supports per-device rollouts.
func (s *Store) DownlinksFor(deviceID string) ([]Downlink, error) {
	rows, err := s.db.Query(
		`SELECT device_id, path, content_type, payload, updated_at
		 FROM downlink
		 WHERE device_id = ? OR device_id = ?
		 ORDER BY device_id DESC, path ASC`,
		deviceID, AllDevices,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Downlink{}
	for rows.Next() {
		var d Downlink
		if err := rows.Scan(&d.DeviceID, &d.Path, &d.ContentType, &d.Payload, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDownlink returns a single downlink row, defaulting to the global one.
func (s *Store) GetDownlink(deviceID, path string) (Downlink, error) {
	if deviceID == "" {
		deviceID = AllDevices
	}
	if path == "" {
		path = DefaultDownlinkPath
	}
	var d Downlink
	err := s.db.QueryRow(
		`SELECT device_id, path, content_type, payload, updated_at
		 FROM downlink WHERE device_id = ? AND path = ?`,
		deviceID, path,
	).Scan(&d.DeviceID, &d.Path, &d.ContentType, &d.Payload, &d.UpdatedAt)
	return d, err
}

// SetDownlink upserts the current downlink for (deviceID, path).
func (s *Store) SetDownlink(deviceID, path, contentType, payload string) (Downlink, error) {
	if deviceID == "" {
		deviceID = AllDevices
	}
	if path == "" {
		path = DefaultDownlinkPath
	}
	if contentType == "" {
		contentType = DefaultDownlinkContentType
	}
	now := nowMillis()
	_, err := s.db.Exec(
		`INSERT INTO downlink (device_id, path, content_type, payload, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(device_id, path)
		 DO UPDATE SET content_type = excluded.content_type,
		               payload      = excluded.payload,
		               updated_at   = excluded.updated_at`,
		deviceID, path, contentType, payload, now,
	)
	if err != nil {
		return Downlink{}, err
	}
	return Downlink{DeviceID: deviceID, Path: path, ContentType: contentType, Payload: payload, UpdatedAt: now}, nil
}

func nowMillis() int64 { return time.Now().UnixMilli() }
