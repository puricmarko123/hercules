package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// sourceHeader is the header CDG uses to carry the device id on relayed
// requests. See cdg/internal/http/ir.go:19 and reader.go:31.
const sourceHeader = "Cdg-Source"

const maxBodyBytes = 1 << 20 // 1 MiB; uplink payloads are tiny

type server struct {
	store *Store
}

func main() {
	dbPath := getenv("HERCULES_DB", "hercules.db")
	port := getenv("PORT", "8088") // default 8088 matches _cdg_run/cdg.yaml

	store, err := OpenStore(dbPath)
	if err != nil {
		log.Fatalf("open store %q: %v", dbPath, err)
	}
	defer store.Close()

	s := &server{store: store}

	mux := http.NewServeMux()
	// Device-facing (relayed by CDG) ---------------------------------------
	mux.HandleFunc("POST /.s/sensor", s.handleSensor) // uplink (primary data path)
	mux.HandleFunc("GET /read", s.handleRead)         // downlink poll
	// Pouch SDK may also send these depending on config; accept & 200 so the
	// device stays happy (Anvil 404s them).
	mux.HandleFunc("POST /.c/status", s.handleAccept)
	mux.HandleFunc("POST /.u/c/main", s.handleAccept)

	// UI + JSON API --------------------------------------------------------
	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /api/readings", s.handleAPIReadings)
	mux.HandleFunc("GET /api/downlink", s.handleAPIGetDownlink)
	mux.HandleFunc("POST /api/downlink", s.handleAPISetDownlink)

	// Test convenience: a JSON ingest mirroring Anvil's POST /telemetry.
	mux.HandleFunc("POST /telemetry", s.handleTelemetry)

	addr := ":" + port
	log.Printf("Hercules listening on %s (db=%s)", addr, dbPath)
	srv := &http.Server{
		Addr:              addr,
		Handler:           logMiddleware(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

// handleSensor ingests POST /.s/sensor. Body is JSON {"temp": <number>} and the
// device id comes from the Cdg-Source header (matches anvil/bin/main.ml:48-52,
// 191-206). Returns 201 Created like Anvil.
func (s *server) handleSensor(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var payload struct {
		Temp *float64 `json:"temp"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Temp == nil {
		http.Error(w, "invalid JSON or missing 'temp'", http.StatusBadRequest)
		return
	}
	deviceID := r.Header.Get(sourceHeader)
	if deviceID == "" {
		deviceID = "unknown"
	}
	if _, err := s.store.AddReading(deviceID, DefaultMetric, *payload.Temp); err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, "ok")
}

// handleAccept accepts POST /.c/status and /.u/c/main with no processing.
func (s *server) handleAccept(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBodyBytes))
	w.WriteHeader(http.StatusOK)
}

// handleRead serves GET /read as multipart/mixed, one part per downlink entry,
// each with Path and Content-Type headers. Matches the contract CDG expects in
// cdg/internal/pouch/reader.go:44-77 and Anvil's anvil/bin/main.ml:178-181,
// 244-249.
func (s *server) handleRead(w http.ResponseWriter, r *http.Request) {
	deviceID := r.Header.Get(sourceHeader)
	if deviceID == "" {
		deviceID = "unknown"
	}
	entries, err := s.store.DownlinksFor(deviceID)
	if err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}

	boundary := randomBoundary()
	w.Header().Set("Content-Type", fmt.Sprintf(`multipart/mixed; boundary="%s"`, boundary))
	w.WriteHeader(http.StatusOK)

	// Hand-build the body to control exact part headers (Path:, Content-Type:),
	// mirroring Anvil's multipart_body byte shape.
	var b strings.Builder
	for _, e := range entries {
		fmt.Fprintf(&b, "--%s\r\n", boundary)
		fmt.Fprintf(&b, "Path: %s\r\n", e.Path)
		fmt.Fprintf(&b, "Content-Type: %s\r\n", e.ContentType)
		fmt.Fprintf(&b, "\r\n%s\r\n", e.Payload)
	}
	fmt.Fprintf(&b, "--%s--\r\n", boundary)
	_, _ = io.WriteString(w, b.String())
}

// handleTelemetry is a test-only JSON ingest: {"device_id":..,"temperature":..}.
// Mirrors Anvil's POST /telemetry (anvil/bin/main.ml:37-46,183-189); the device
// does not use this.
func (s *server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var p struct {
		DeviceID    string   `json:"device_id"`
		Temperature *float64 `json:"temperature"`
	}
	if err := json.Unmarshal(body, &p); err != nil || p.Temperature == nil || p.DeviceID == "" {
		http.Error(w, "invalid JSON or missing fields", http.StatusBadRequest)
		return
	}
	if _, err := s.store.AddReading(p.DeviceID, DefaultMetric, *p.Temperature); err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
	_, _ = io.WriteString(w, "ok")
}

func (s *server) handleAPIReadings(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit == 0 {
		limit = 100
	}
	metric := r.URL.Query().Get("metric")
	device := r.URL.Query().Get("device")
	readings, err := s.store.RecentReadings(metric, device, limit)
	if err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, readings)
}

func (s *server) handleAPIGetDownlink(w http.ResponseWriter, r *http.Request) {
	d, err := s.store.GetDownlink(r.URL.Query().Get("device"), r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// handleAPISetDownlink sets the current downlink. Accepts JSON
// {"payload":..,"path":..?,"content_type":..?} or form field "payload".
func (s *server) handleAPISetDownlink(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Payload     string `json:"payload"`
		Path        string `json:"path"`
		ContentType string `json:"content_type"`
		Device      string `json:"device"`
	}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		body, _ := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err := json.Unmarshal(body, &in); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
	} else {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "invalid form", http.StatusBadRequest)
			return
		}
		in.Payload = r.FormValue("payload")
		in.Path = r.FormValue("path")
		in.ContentType = r.FormValue("content_type")
		in.Device = r.FormValue("device")
	}
	if strings.TrimSpace(in.Payload) == "" {
		http.Error(w, "payload is empty", http.StatusBadRequest)
		return
	}
	d, err := s.store.SetDownlink(in.Device, in.Path, in.ContentType, in.Payload)
	if err != nil {
		http.Error(w, "store error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

// --- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randomBoundary() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return fmt.Sprintf("hercules%x", buf)
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s (%s)", r.Method, r.URL.Path, r.Header.Get(sourceHeader), time.Since(start))
	})
}
