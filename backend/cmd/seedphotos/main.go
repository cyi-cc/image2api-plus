// seedphotos replaces the seeded test images with real photography
// (picsum.photos) keyed to each event's ratio, overwriting the same object
// keys so no DB changes are needed. Dev/test utility only.
package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"backend/internal/storage"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func thumbJPEG(src image.Image, width int) []byte {
	b := src.Bounds()
	scale := float64(width) / float64(b.Dx())
	th := int(float64(b.Dy()) * scale)
	dst := image.NewRGBA(image.Rect(0, 0, width, th))
	for y := 0; y < th; y++ {
		for x := 0; x < width; x++ {
			dst.Set(x, y, src.At(int(float64(x)/scale), int(float64(y)/scale)))
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82}); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func dims(ratio string) (int, int) {
	switch ratio {
	case "16:9":
		return 1280, 720
	case "9:16":
		return 720, 1280
	case "4:3":
		return 1024, 768
	default:
		return 1024, 1024
	}
}

func main() {
	dsn := env("POSTGRES_DSN", "host=localhost user=postgres password=postgres dbname=vivid_ai port=5432 sslmode=disable TimeZone=Asia/Shanghai")
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	type row struct {
		ID    string
		File  string
		Ratio string
	}
	var rows []row
	if err := db.Raw("SELECT id, file, ratio FROM event_logs WHERE status='success' AND file<>'' ORDER BY ts DESC LIMIT 20").Scan(&rows).Error; err != nil {
		log.Fatalf("query: %v", err)
	}
	if len(rows) == 0 {
		log.Fatal("no rows")
	}
	store := storage.New(env("RUSTFS_ENDPOINT", "http://rustfs:9000"), env("RUSTFS_BUCKET", "vivid-ai"), os.Getenv("RUSTFS_ACCESS_KEY"), os.Getenv("RUSTFS_SECRET_KEY"))
	ctx := context.Background()
	hc := &http.Client{Timeout: 30 * time.Second}
	for i, r := range rows {
		w, h := dims(r.Ratio)
		url := fmt.Sprintf("https://picsum.photos/seed/img2api-%d/%d/%d", i+1, w, h)
		resp, err := hc.Get(url)
		if err != nil {
			log.Printf("[%s] fetch: %v", r.ID, err)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || len(body) < 1000 {
			log.Printf("[%s] bad body", r.ID)
			continue
		}
		if err := store.Put(ctx, r.File, body, "image/jpeg"); err != nil {
			log.Printf("[%s] put: %v", r.ID, err)
			continue
		}
		if img, _, derr := image.Decode(bytes.NewReader(body)); derr == nil {
			_ = store.Put(ctx, r.File+".thumb.jpg", thumbJPEG(img, 320), "image/jpeg")
		}
		fmt.Printf("  [%02d] %s <- %s\n", i+1, r.File, url)
	}
	fmt.Println("done: photos replaced")
}
