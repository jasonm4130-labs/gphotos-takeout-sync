//go:build ignore

// mock_immich is a lightweight HTTP/1.1 mock Immich server compatible with
// immich-go v0.32.0 for reproducible local and container benchmarks.
package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

type statsSnapshot struct {
	AssetsUploaded   int64  `json:"assets_uploaded"`
	AssetBytes       int64  `json:"asset_bytes"`
	AlbumsCreated    int64  `json:"albums_created"`
	AlbumAssetsAdded int64  `json:"album_assets_added"`
	MetadataUpdated  int64  `json:"metadata_updated"`
	TotalRequests    int64  `json:"total_requests"`
	ErrorsReturned   int64  `json:"errors_returned"`
	LastError        string `json:"last_error,omitempty"`
}

func main() {
	listenAddr := flag.String("listen", "127.0.0.1:2283", "listen address")
	expectedKey := flag.String("api-key", "", "if non-empty, require matching x-api-key header")
	failAfter := flag.Int64("fail-after", 0, "if >0, return HTTP 500 on POST /api/assets after N uploads")
	statsFile := flag.String("stats-file", "", "optional path to write JSON stats on shutdown")
	readyFile := flag.String("ready-file", "", "optional path to touch once listening")
	flag.Parse()

	var (
		mu               sync.Mutex
		albums           = make(map[string]map[string]any)
		albumByName      = make(map[string]string)
		assetsUploaded   atomic.Int64
		assetBytes       atomic.Int64
		albumsCreated    atomic.Int64
		albumAssetsAdded atomic.Int64
		metadataUpdated  atomic.Int64
		totalRequests    atomic.Int64
		errorsReturned   atomic.Int64
		albumSeq         atomic.Int64
		tagSeq           atomic.Int64
	)

	snap := func() statsSnapshot {
		return statsSnapshot{
			AssetsUploaded:   assetsUploaded.Load(),
			AssetBytes:       assetBytes.Load(),
			AlbumsCreated:    albumsCreated.Load(),
			AlbumAssetsAdded: albumAssetsAdded.Load(),
			MetadataUpdated:  metadataUpdated.Load(),
			TotalRequests:    totalRequests.Load(),
			ErrorsReturned:   errorsReturned.Load(),
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/__stats" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(snap())
			return
		}
		if p == "/__reset" && r.Method == http.MethodPost {
			mu.Lock()
			albums = make(map[string]map[string]any)
			albumByName = make(map[string]string)
			mu.Unlock()
			assetsUploaded.Store(0)
			assetBytes.Store(0)
			albumsCreated.Store(0)
			albumAssetsAdded.Store(0)
			metadataUpdated.Store(0)
			totalRequests.Store(0)
			errorsReturned.Store(0)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}

		totalRequests.Add(1)

		if *expectedKey != "" && p != "/api/server/ping" {
			got := r.Header.Get("x-api-key")
			if got == "" {
				got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			}
			if got != *expectedKey {
				errorsReturned.Add(1)
				http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")

		switch {
		case p == "/api/server/ping":
			_, _ = w.Write([]byte(`{"res":"pong"}`))
		case p == "/api/server/about":
			_, _ = w.Write([]byte(`{"version":"2.4.0","versionUrl":"https://github.com/immich-app/immich/releases/tag/v2.4.0"}`))
		case p == "/api/server/version":
			_, _ = w.Write([]byte(`{"major":2,"minor":4,"patch":0}`))
		case p == "/api/server/config":
			_, _ = w.Write([]byte(`{"isInitialized":true,"trashDays":30,"externalDomain":"","loginPageMessage":""}`))
		case p == "/api/server/features":
			_, _ = w.Write([]byte(`{"trash":true,"map":true}`))
		case p == "/api/server/media-types":
			_, _ = w.Write([]byte(`{"video":[".mp4",".mov",".m4v"],"image":[".jpg",".jpeg",".png",".heic",".webp",".gif"],"sidecar":[".xmp"]}`))
		case p == "/api/users/me":
			_, _ = w.Write([]byte(`{"id":"00000000-0000-0000-0000-000000000001","email":"bench@example.invalid","name":"Bench"}`))
		case p == "/api/assets/statistics" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"images":0,"videos":0,"total":0}`))
		case p == "/api/search/metadata" && r.Method == http.MethodPost:
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{"albums":{"total":0,"count":0,"items":[]},"assets":{"total":0,"count":0,"items":[]}}`))
		case p == "/api/assets/bulk-upload-check" && r.Method == http.MethodPost:
			body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
			if err != nil {
				errorsReturned.Add(1)
				http.Error(w, `{"message":"bad body"}`, http.StatusBadRequest)
				return
			}
			var req struct {
				Assets []struct {
					ID string `json:"id"`
				} `json:"assets"`
			}
			_ = json.Unmarshal(body, &req)
			type res struct {
				ID     string `json:"id"`
				Action string `json:"action"`
			}
			out := struct {
				Results []res `json:"results"`
			}{}
			for _, a := range req.Assets {
				out.Results = append(out.Results, res{ID: a.ID, Action: "accept"})
			}
			_ = json.NewEncoder(w).Encode(out)
		case p == "/api/assets" && r.Method == http.MethodPost:
			if *failAfter > 0 && assetsUploaded.Load() >= *failAfter {
				_, _ = io.Copy(io.Discard, r.Body)
				errorsReturned.Add(1)
				http.Error(w, `{"message":"injected failure"}`, http.StatusInternalServerError)
				return
			}
			mr, err := r.MultipartReader()
			if err != nil {
				errorsReturned.Add(1)
				http.Error(w, `{"message":"multipart required"}`, http.StatusBadRequest)
				return
			}
			var nBytes int64
			var deviceAssetID string
			for {
				part, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					errorsReturned.Add(1)
					http.Error(w, `{"message":"multipart read error"}`, http.StatusBadRequest)
					return
				}
				name := part.FormName()
				if name == "deviceAssetId" {
					b, _ := io.ReadAll(io.LimitReader(part, 1024))
					deviceAssetID = string(b)
				} else if name == "assetData" {
					n, _ := io.Copy(io.Discard, part)
					nBytes += n
				} else {
					_, _ = io.Copy(io.Discard, part)
				}
				_ = part.Close()
			}
			seq := assetsUploaded.Add(1)
			assetBytes.Add(nBytes)
			sum := sha1.Sum([]byte(fmt.Sprintf("%d:%s", seq, deviceAssetID)))
			h := hex.EncodeToString(sum[:16])
			id := fmt.Sprintf("%s-%s-4%s-8%s-%s", h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "created"})
		case strings.HasPrefix(p, "/api/assets/") && r.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			metadataUpdated.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case p == "/api/albums" && r.Method == http.MethodGet:
			mu.Lock()
			list := make([]map[string]any, 0, len(albums))
			for _, a := range albums {
				list = append(list, a)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(list)
		case p == "/api/albums" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			var req struct {
				AlbumName string   `json:"albumName"`
				AssetIDs  []string `json:"assetIds"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			id, ok := albumByName[req.AlbumName]
			if !ok {
				seq := albumSeq.Add(1)
				id = fmt.Sprintf("10000000-0000-4000-8000-%012d", seq)
				albumByName[req.AlbumName] = id
				albums[id] = map[string]any{
					"id":         id,
					"albumName":  req.AlbumName,
					"assetCount": len(req.AssetIDs),
				}
				albumsCreated.Add(1)
			}
			mu.Unlock()
			albumAssetsAdded.Add(int64(len(req.AssetIDs)))
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "albumName": req.AlbumName})
		case strings.HasPrefix(p, "/api/albums/") && strings.HasSuffix(p, "/assets") && r.Method == http.MethodPut:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(body, &req)
			albumAssetsAdded.Add(int64(len(req.IDs)))
			out := make([]map[string]any, 0, len(req.IDs))
			for _, id := range req.IDs {
				out = append(out, map[string]any{"id": id, "success": true})
			}
			_ = json.NewEncoder(w).Encode(out)
		case p == "/api/tags" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`[]`))
		case p == "/api/tags" && (r.Method == http.MethodPost || r.Method == http.MethodPut):
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var req struct {
				Tags []string `json:"tags"`
				Name string   `json:"name"`
			}
			_ = json.Unmarshal(body, &req)
			if len(req.Tags) > 0 {
				var out []map[string]any
				for _, t := range req.Tags {
					seq := tagSeq.Add(1)
					out = append(out, map[string]any{
						"id":    fmt.Sprintf("20000000-0000-4000-8000-%012d", seq),
						"name":  t,
						"value": t,
					})
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			seq := tagSeq.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    fmt.Sprintf("20000000-0000-4000-8000-%012d", seq),
				"name":  req.Name,
				"value": req.Name,
			})
		case strings.HasPrefix(p, "/api/tags/") && strings.HasSuffix(p, "/assets") && r.Method == http.MethodPut:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var req struct {
				IDs []string `json:"ids"`
			}
			_ = json.Unmarshal(body, &req)
			out := make([]map[string]any, 0, len(req.IDs))
			for _, id := range req.IDs {
				out = append(out, map[string]any{"id": id, "success": true})
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(p, "/api/jobs/"):
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{}`))
		default:
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write([]byte(`{}`))
		}
	})

	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", *listenAddr, err)
	}
	if *readyFile != "" {
		_ = os.WriteFile(*readyFile, []byte(ln.Addr().String()+"\n"), 0o644)
	}
	log.Printf("mock-immich listening on %s", ln.Addr().String())

	srv := &http.Server{Handler: mux}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		if *statsFile != "" {
			b, _ := json.MarshalIndent(snap(), "", "  ")
			_ = os.WriteFile(*statsFile, b, 0o644)
		}
		_ = srv.Close()
	}()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
	if *statsFile != "" {
		b, _ := json.MarshalIndent(snap(), "", "  ")
		_ = os.WriteFile(*statsFile, b, 0o644)
	}
}
