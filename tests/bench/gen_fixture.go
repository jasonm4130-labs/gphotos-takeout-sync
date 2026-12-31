//go:build ignore

// gen_fixture generates deterministic multi-chunk synthetic Google Takeout
// .tgz archives containing valid JPEGs, .supplemental-metadata.json sidecars,
// album metadata.json files, and a cross-chunk photo+sidecar+album split.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
)

// Minimal valid 1x1 JPEG (161 bytes).
var minJPEG = []byte{
	0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01, 0x01, 0x00, 0x00, 0x01,
	0x00, 0x01, 0x00, 0x00, 0xff, 0xdb, 0x00, 0x43, 0x00, 0x03, 0x02, 0x02, 0x03, 0x02, 0x02, 0x03,
	0x03, 0x03, 0x03, 0x04, 0x03, 0x03, 0x04, 0x05, 0x08, 0x05, 0x05, 0x04, 0x04, 0x05, 0x0a, 0x07,
	0x07, 0x06, 0x08, 0x0c, 0x0a, 0x0c, 0x0c, 0x0b, 0x0a, 0x0b, 0x0b, 0x0d, 0x0e, 0x12, 0x10, 0x0d,
	0x0e, 0x11, 0x0e, 0x0b, 0x0b, 0x10, 0x16, 0x10, 0x11, 0x13, 0x14, 0x15, 0x15, 0x15, 0x0c, 0x0f,
	0x17, 0x18, 0x16, 0x14, 0x18, 0x12, 0x14, 0x15, 0x14, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01,
	0x00, 0x01, 0x01, 0x01, 0x11, 0x00, 0xff, 0xc4, 0x00, 0x14, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x09, 0xff, 0xc4, 0x00, 0x14,
	0x10, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0xff, 0xda, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3f, 0x00, 0xd2, 0xcf, 0x20, 0xff,
	0xd9,
}

type chunkInfo struct {
	File   string `json:"file"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type fixtureManifest struct {
	BatchID       string      `json:"batch_id"`
	Chunks        []chunkInfo `json:"chunks"`
	TotalAssets   int         `json:"total_assets"`
	TotalSidecars int         `json:"total_sidecars"`
	TotalAlbums   int         `json:"total_albums"`
	TotalRawBytes int64       `json:"total_raw_bytes"`
	TotalTgzBytes int64       `json:"total_tgz_bytes"`
}

// makeJPEG builds a deterministic valid JPEG of approximately targetBytes
// using incompressible pseudo-random bytes inside JPEG COM segments (0xFFFE).
func makeJPEG(seed uint64, index int, targetBytes int) []byte {
	if targetBytes <= len(minJPEG) {
		out := make([]byte, len(minJPEG))
		copy(out, minJPEG)
		return out
	}
	var buf bytes.Buffer
	// Copy SOI + header up to EOI (last 2 bytes 0xff 0xd9).
	buf.Write(minJPEG[:len(minJPEG)-2])
	need := targetBytes - len(minJPEG)
	state := seed ^ uint64(index)*0x9e3779b97f4a7c15 ^ 0xbf58476d1ce4e5b9
	var block [65500]byte
	for need > 0 {
		chunk := min(need, 65500)
		// Write COM marker 0xFFFE + 2-byte length (includes length bytes).
		buf.WriteByte(0xff)
		buf.WriteByte(0xfe)
		var hdr [2]byte
		binary.BigEndian.PutUint16(hdr[:], uint16(chunk+2))
		buf.Write(hdr[:])
		for off := 0; off < chunk; off += 8 {
			state ^= state >> 12
			state ^= state << 25
			state ^= state >> 27
			val := state * 0x2545F4914F6CDD1D
			var tmp [8]byte
			binary.LittleEndian.PutUint64(tmp[:], val)
			n := min(8, chunk-off)
			copy(block[off:off+n], tmp[:n])
		}
		buf.Write(block[:chunk])
		need -= chunk
	}
	buf.WriteByte(0xff)
	buf.WriteByte(0xd9)
	return buf.Bytes()
}

func makeSidecar(title string, ts int64) []byte {
	b, _ := json.Marshal(map[string]any{
		"title": title,
		"photoTakenTime": map[string]string{
			"timestamp": fmt.Sprintf("%d", ts),
			"formatted": "Dec 31, 2026, 12:00:00 AM UTC",
		},
		"creationTime": map[string]string{
			"timestamp": fmt.Sprintf("%d", ts),
			"formatted": "Dec 31, 2026, 12:00:00 AM UTC",
		},
	})
	return b
}

func main() {
	outDir := flag.String("out", "", "output directory for .tgz chunks")
	batchID := flag.String("batch-id", "takeout-20261201T040000Z", "Takeout batch prefix")
	chunks := flag.Int("chunks", 3, "number of .tgz chunks")
	assetsPerChunk := flag.Int("assets-per-chunk", 300, "assets per chunk")
	assetBytes := flag.Int("asset-bytes", 327680, "approximate JPEG size in bytes")
	albumsPerBatch := flag.Int("albums", 6, "number of album folders across batch")
	readonlyMode := flag.Bool("readonly-modes", true, "emit 0444 files / 0555 dirs on some entries")
	seed := flag.Uint64("seed", 42, "PRNG seed")
	manifestOut := flag.String("manifest", "", "optional path to write manifest JSON")
	flag.Parse()

	if *outDir == "" {
		log.Fatal("--out is required")
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		log.Fatalf("mkdir %s: %v", *outDir, err)
	}

	var manifest fixtureManifest
	manifest.BatchID = *batchID
	seenAlbums := make(map[string]bool)
	assetIdx := 0

	for c := 1; c <= *chunks; c++ {
		filename := fmt.Sprintf("%s-%03d.tgz", *batchID, c)
		fullPath := filepath.Join(*outDir, filename)
		f, err := os.Create(fullPath)
		if err != nil {
			log.Fatalf("create %s: %v", fullPath, err)
		}
		h := sha256.New()
		mw := io.MultiWriter(f, h)
		gw, _ := gzip.NewWriterLevel(mw, gzip.BestSpeed)
		tw := tar.NewWriter(gw)

		dirsMade := make(map[string]bool)
		writeDir := func(rel string, mode int64) {
			if dirsMade[rel] {
				return
			}
			dirsMade[rel] = true
			_ = tw.WriteHeader(&tar.Header{
				Name:     rel + "/",
				Mode:     mode,
				Typeflag: tar.TypeDir,
			})
		}
		writeFile := func(rel string, data []byte, mode int64) {
			_ = tw.WriteHeader(&tar.Header{
				Name:     rel,
				Mode:     mode,
				Size:     int64(len(data)),
				Typeflag: tar.TypeReg,
			})
			_, _ = tw.Write(data)
			manifest.TotalRawBytes += int64(len(data))
		}

		writeDir("Takeout", 0o755)
		dirMode := int64(0o755)
		fileMode := int64(0o644)
		if *readonlyMode && c == 1 {
			dirMode = 0o555
			fileMode = 0o444
		}
		writeDir("Takeout/Google Photos", dirMode)

		yearDir := "Takeout/Google Photos/Photos from 2026"
		writeDir(yearDir, dirMode)

		for i := 0; i < *assetsPerChunk; i++ {
			assetIdx++
			targetDir := yearDir
			if *albumsPerBatch > 0 && i%4 == 0 {
				albumNum := ((assetIdx - 1) % *albumsPerBatch) + 1
				albumName := fmt.Sprintf("Album %02d", albumNum)
				targetDir = fmt.Sprintf("Takeout/Google Photos/%s", albumName)
				writeDir(targetDir, dirMode)
				if !seenAlbums[albumName] {
					seenAlbums[albumName] = true
					meta, _ := json.Marshal(map[string]string{"title": albumName})
					writeFile(targetDir+"/metadata.json", meta, fileMode)
					manifest.TotalSidecars++
					manifest.TotalAlbums++
				}
			}

			name := fmt.Sprintf("IMG_%06d.jpg", assetIdx)
			jpg := makeJPEG(*seed, assetIdx, *assetBytes)
			sc := makeSidecar(name, 1767139200+int64(assetIdx))
			writeFile(targetDir+"/"+name, jpg, fileMode)
			manifest.TotalAssets++
			writeFile(targetDir+"/"+name+".supplemental-metadata.json", sc, fileMode)
			manifest.TotalSidecars++
		}

		// Cross-chunk split test: album metadata + photo at end of chunk 1,
		// matching sidecar + second album photo at start of chunk 2.
		if *chunks >= 2 && c == 1 {
			crossDir := "Takeout/Google Photos/Cross Chunk Album"
			writeDir(crossDir, 0o755)
			meta, _ := json.Marshal(map[string]string{"title": "Cross Chunk Album"})
			writeFile(crossDir+"/metadata.json", meta, 0o644)
			manifest.TotalSidecars++
			manifest.TotalAlbums++
			seenAlbums["Cross Chunk Album"] = true

			assetIdx++
			jpg := makeJPEG(*seed, assetIdx, *assetBytes)
			writeFile(crossDir+"/CROSS_001.jpg", jpg, 0o644)
			manifest.TotalAssets++
		}
		if *chunks >= 2 && c == 2 {
			crossDir := "Takeout/Google Photos/Cross Chunk Album"
			writeDir(crossDir, 0o755)
			sc := makeSidecar("CROSS_001.jpg", 1767140000)
			writeFile(crossDir+"/CROSS_001.jpg.supplemental-metadata.json", sc, 0o644)
			manifest.TotalSidecars++

			assetIdx++
			jpg := makeJPEG(*seed, assetIdx, *assetBytes)
			sc2 := makeSidecar("CROSS_002.jpg", 1767140001)
			writeFile(crossDir+"/CROSS_002.jpg", jpg, 0o644)
			writeFile(crossDir+"/CROSS_002.jpg.supplemental-metadata.json", sc2, 0o644)
			manifest.TotalAssets++
			manifest.TotalSidecars++
		}

		if err := tw.Close(); err != nil {
			log.Fatalf("tar close: %v", err)
		}
		if err := gw.Close(); err != nil {
			log.Fatalf("gzip close: %v", err)
		}
		if err := f.Close(); err != nil {
			log.Fatalf("file close: %v", err)
		}

		st, err := os.Stat(fullPath)
		if err != nil {
			log.Fatalf("stat %s: %v", fullPath, err)
		}
		sum := hex.EncodeToString(h.Sum(nil))
		manifest.Chunks = append(manifest.Chunks, chunkInfo{
			File:   filename,
			SHA256: sum,
			Bytes:  st.Size(),
		})
		manifest.TotalTgzBytes += st.Size()
	}

	out, _ := json.MarshalIndent(manifest, "", "  ")
	if *manifestOut != "" {
		if err := os.WriteFile(*manifestOut, out, 0o644); err != nil {
			log.Fatalf("write manifest: %v", err)
		}
	}
	fmt.Println(string(out))
}
