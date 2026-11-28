package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/rahuldean/property-inspector/inspector"
)

const (
	multipartOverheadBytes = 1 << 20 // 1 MiB for form metadata/boundaries
	responseCacheMaxItems  = 128
	responseCacheTTL       = 24 * time.Hour
)

func main() {
	healthCheck := flag.Bool("health-check", false, "run HTTP health check and exit")
	flag.Parse()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	if *healthCheck {
		os.Exit(runHealthCheck(port))
	}

	litellmURL := os.Getenv("LITELLM_URL")
	if litellmURL == "" {
		litellmURL = "http://localhost:4000"
	}

	model := os.Getenv("LITELLM_MODEL")
	if model == "" {
		model = "inspector"
	}

	maxUploadMB := 16
	if v := os.Getenv("MAX_UPLOAD_MB"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			maxUploadMB = n
		}
	}

	client := inspector.NewClient(
		inspector.WithBaseURL(litellmURL),
		inspector.WithModel(model),
		inspector.WithAPIKey(os.Getenv("LITELLM_API_KEY")),
		inspector.WithCFAccessClientID(os.Getenv("CF_ACCESS_CLIENT_ID")),
		inspector.WithCFAccessClientSecret(os.Getenv("CF_ACCESS_CLIENT_SECRET")),
	)

	var dbLogger *DBLogger
	if dbURL := os.Getenv("DATABASE_URL"); dbURL != "" {
		var err error
		dbLogger, err = newDBLogger(context.Background(), dbURL)
		if err != nil {
			log.Printf("db logger init failed (logging disabled): %v", err)
		} else {
			log.Println("inspection logging enabled (PostgreSQL)")
		}
	}

	cache := newResponseCache(responseCacheMaxItems, responseCacheTTL)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handleHealth)
	mux.HandleFunc("POST /analyze", handleAnalyze(client, model, int64(maxUploadMB), dbLogger, cache))
	mux.HandleFunc("POST /compare", handleCompare(client, model, int64(maxUploadMB), dbLogger, cache))

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      180 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("starting server on :%s (litellm: %s, model: %s, max_upload_mb: %d)", port, litellmURL, model, maxUploadMB)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down server...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http server shutdown error: %v", err)
	}
	if dbLogger != nil {
		if err := dbLogger.Close(shutdownCtx); err != nil {
			log.Printf("db logger close error: %v", err)
		}
	}
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func runHealthCheck(port string) int {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/health")
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func handleAnalyze(client *inspector.Client, model string, maxUploadMB int64, dbLogger *DBLogger, cache *responseCache) http.HandlerFunc {
	maxBytes := maxUploadMB << 20
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes+multipartOverheadBytes)

		if err := r.ParseMultipartForm(maxBytes); err != nil {
			httpError(w, "request too large or invalid form", http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}

		file, header, err := r.FormFile("image")
		if err != nil {
			httpError(w, "missing 'image' field", http.StatusBadRequest)
			return
		}
		defer file.Close()

		imgBytes, err := readLimitedBytes(file, maxBytes)
		if err != nil {
			httpError(w, "failed to read image", http.StatusBadRequest)
			return
		}

		meta := inspector.RoomMeta{
			RoomName:    r.FormValue("room_name"),
			FloorUnit:   r.FormValue("floor_unit"),
			InspectedAt: time.Now(),
		}
		if meta.RoomName == "" {
			meta.RoomName = "Unknown Room"
		}

		cacheKey := buildCacheKey("analyze", model, meta.RoomName, meta.FloorUnit, imgBytes)
		if cached, ok := cache.Get(cacheKey); ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			_, _ = w.Write(cached)
			return
		}

		result, err := client.AnalyzeRoomBytes(r.Context(), imgBytes, header.Filename, meta)
		elapsed := time.Since(start).Milliseconds()
		if err != nil {
			log.Printf("analyze error: %v", err)
			httpError(w, fmt.Sprintf("analysis failed: %v", err), http.StatusBadGateway)
			if dbLogger != nil {
				dbLogger.LogAsync(inspectionRow{
					ID:             newUUID(),
					RoomName:       meta.RoomName,
					FloorUnit:      meta.FloorUnit,
					Endpoint:       "/analyze",
					ModelUsed:      model,
					ResponseTimeMs: elapsed,
					Error:          true,
					InspectedAt:    meta.InspectedAt,
				})
			}
			return
		}

		payload, err := json.Marshal(result)
		if err != nil {
			httpError(w, "failed to encode response", http.StatusInternalServerError)
			return
		}
		cache.Set(cacheKey, payload)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "MISS")
		_, _ = w.Write(payload)

		if dbLogger != nil {
			dbLogger.LogAsync(inspectionRow{
				ID:               newUUID(),
				RoomName:         meta.RoomName,
				FloorUnit:        meta.FloorUnit,
				Endpoint:         "/analyze",
				ModelUsed:        model,
				OverallCondition: result.OverallCondition,
				AfterIssueCount:  int64Ptr(int64(len(result.Issues))),
				ResponseTimeMs:   elapsed,
				Error:            false,
				InspectedAt:      meta.InspectedAt,
			})
		}
	}
}

func handleCompare(client *inspector.Client, model string, maxUploadMB int64, dbLogger *DBLogger, cache *responseCache) http.HandlerFunc {
	maxFileBytes := maxUploadMB << 20
	maxTotalBytes := maxFileBytes*2 + multipartOverheadBytes
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		r.Body = http.MaxBytesReader(w, r.Body, maxTotalBytes)

		if err := r.ParseMultipartForm(maxFileBytes * 2); err != nil {
			httpError(w, "request too large or invalid form", http.StatusBadRequest)
			return
		}
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}

		beforeFile, beforeHeader, err := r.FormFile("before")
		if err != nil {
			httpError(w, "missing 'before' field", http.StatusBadRequest)
			return
		}
		defer beforeFile.Close()

		afterFile, afterHeader, err := r.FormFile("after")
		if err != nil {
			httpError(w, "missing 'after' field", http.StatusBadRequest)
			return
		}
		defer afterFile.Close()

		beforeBytes, err := readLimitedBytes(beforeFile, maxFileBytes)
		if err != nil {
			httpError(w, "failed to read before image", http.StatusBadRequest)
			return
		}

		afterBytes, err := readLimitedBytes(afterFile, maxFileBytes)
		if err != nil {
			httpError(w, "failed to read after image", http.StatusBadRequest)
			return
		}

		meta := inspector.RoomMeta{
			RoomName:    r.FormValue("room_name"),
			FloorUnit:   r.FormValue("floor_unit"),
			InspectedAt: time.Now(),
		}
		if meta.RoomName == "" {
			meta.RoomName = "Unknown Room"
		}

		cacheKey := buildCacheKey("compare", model, meta.RoomName, meta.FloorUnit, beforeBytes, afterBytes)
		if cached, ok := cache.Get(cacheKey); ok {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Cache", "HIT")
			_, _ = w.Write(cached)
			return
		}

		result, err := client.CompareInspectionsBytes(r.Context(), beforeBytes, beforeHeader.Filename, afterBytes, afterHeader.Filename, meta)
		elapsed := time.Since(start).Milliseconds()
		if err != nil {
			log.Printf("compare error: %v", err)
			httpError(w, fmt.Sprintf("comparison failed: %v", err), http.StatusBadGateway)
			if dbLogger != nil {
				dbLogger.LogAsync(inspectionRow{
					ID:             newUUID(),
					RoomName:       meta.RoomName,
					FloorUnit:      meta.FloorUnit,
					Endpoint:       "/compare",
					ModelUsed:      model,
					ResponseTimeMs: elapsed,
					Error:          true,
					InspectedAt:    meta.InspectedAt,
				})
			}
			return
		}

		payload, err := json.Marshal(result)
		if err != nil {
			httpError(w, "failed to encode response", http.StatusInternalServerError)
			return
		}
		cache.Set(cacheKey, payload)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cache", "MISS")
		_, _ = w.Write(payload)

		if dbLogger != nil {
			dbLogger.LogAsync(inspectionRow{
				ID:               newUUID(),
				RoomName:         meta.RoomName,
				FloorUnit:        meta.FloorUnit,
				Endpoint:         "/compare",
				ModelUsed:        model,
				OverallCondition: result.AfterAnalysis.OverallCondition,
				BeforeIssueCount: int64Ptr(int64(len(result.BeforeAnalysis.Issues))),
				AfterIssueCount:  int64Ptr(int64(len(result.AfterAnalysis.Issues))),
				ResponseTimeMs:   elapsed,
				Error:            false,
				InspectedAt:      meta.InspectedAt,
			})
		}
	}
}

func readLimitedBytes(src io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(src, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return data, nil
}

func httpError(w http.ResponseWriter, msg string, code int) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("failed to write JSON response: %v", err)
	}
}

func buildCacheKey(endpoint, model, roomName, floorUnit string, blobs ...[]byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(endpoint + "|" + model + "|" + roomName + "|" + floorUnit))
	for _, b := range blobs {
		sum := sha256.Sum256(b)
		_, _ = h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

type cacheEntry struct {
	payload   []byte
	expiresAt time.Time
}

// responseCache is a bounded, TTL-based in-memory cache for serialized JSON responses.
type responseCache struct {
	mu       sync.RWMutex
	maxItems int
	ttl      time.Duration
	entries  map[string]cacheEntry
	order    []string
}

func newResponseCache(maxItems int, ttl time.Duration) *responseCache {
	return &responseCache{
		maxItems: maxItems,
		ttl:      ttl,
		entries:  make(map[string]cacheEntry, maxItems),
		order:    make([]string, 0, maxItems),
	}
}

func (c *responseCache) Get(key string) ([]byte, bool) {
	c.mu.RLock()
	entry, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	return entry.payload, true
}

func (c *responseCache) Set(key string, payload []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists {
		if len(c.order) >= c.maxItems {
			evict := c.order[0]
			c.order = c.order[1:]
			delete(c.entries, evict)
		}
		c.order = append(c.order, key)
	}
	c.entries[key] = cacheEntry{
		payload:   payload,
		expiresAt: time.Now().Add(c.ttl),
	}
}
