// seedgallery inserts 20 finished image generations for a user so the
// playground gallery (大图 + 缩略图条) can be tested end-to-end: real objects
// in rustfs + matching event_logs rows. NOT for production use.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log"
	"math/big"
	"os"
	"strings"
	"time"

	"backend/internal/model"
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

func randUpper(n int) string {
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	for i := range out {
		x, _ := rand.Int(rand.Reader, big.NewInt(int64(len(alpha))))
		out[i] = alpha[x.Int64()]
	}
	return string(out)
}

func sanitize(v string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(v) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// gradientPNG draws a deterministic-but-varied gradient with blobs.
func gradientPNG(seed, w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	hue := float64(seed%12) / 12.0
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			fx, fy := float64(x)/float64(w), float64(y)/float64(h)
			r := uint8(80 + 140*((fx+hue)-float64(int(fx+hue))))
			g := uint8(60 + 160*(fy*0.9+0.05))
			b := uint8(120 + 120*((1-fx)*fy))
			img.Set(x, y, color.RGBA{r, g, b, 255})
		}
	}
	// soft circles for visual variety
	for c := 0; c < 5; c++ {
		cx := (seed*97 + c*211) % w
		cy := (seed*53 + c*157) % h
		rad := w/6 + (c*37)%(w/8)
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dx, dy := x-cx, y-cy
				if dx*dx+dy*dy < rad*rad {
					p := img.RGBAAt(x, y)
					img.Set(x, y, color.RGBA{min255(int(p.R) + 40), min255(int(p.G) + 30), min255(int(p.B) + 20), 255})
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatal(err)
	}
	return buf.Bytes()
}

func min255(v int) uint8 {
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func thumbJPEG(pngBytes []byte, width int) []byte {
	src, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		log.Fatal(err)
	}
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

func main() {
	dsn := env("POSTGRES_DSN", "host=localhost user=postgres password=postgres dbname=vivid_ai port=5432 sslmode=disable TimeZone=Asia/Shanghai")
	endpoint := env("RUSTFS_ENDPOINT", "http://rustfs:9000")
	bucket := env("RUSTFS_BUCKET", "vivid-ai")
	ak := env("RUSTFS_ACCESS_KEY", "")
	sk := env("RUSTFS_SECRET_KEY", "")
	match := env("SEED_USER", "chiyi")

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	var users []model.User
	if err := db.Raw("SELECT * FROM users WHERE email ILIKE ? OR name ILIKE ? LIMIT 5", "%"+match+"%", "%"+match+"%").Scan(&users).Error; err != nil {
		log.Fatalf("find user: %v", err)
	}
	if len(users) == 0 {
		log.Fatalf("no user matching %q", match)
	}
	u := users[0]
	owner := sanitize(u.Name)
	if owner == "" {
		owner = sanitize(strings.Split(u.Email, "@")[0])
	}
	if owner == "" {
		owner = u.ID
	}
	log.Printf("seeding for user %s <%s>, owner dir %q", u.ID, u.Email, owner)

	// Prefer real model ids so the gallery shows believable names.
	var modelIDs []string
	_ = db.Raw("SELECT id FROM model_configs WHERE type='image' AND deleted_at IS NULL LIMIT 5").Scan(&modelIDs)
	if len(modelIDs) == 0 {
		modelIDs = []string{"seedream-4"}
	}

	store := storage.New(endpoint, bucket, ak, sk)
	ctx := context.Background()

	prompts := []string{
		"一只穿宇航服的橘猫漂浮在星云中,电影感打光,超写实",
		"极简日式庭院,晨雾枯山水,柔和自然光",
		"赛博朋克雨夜街道,霓虹倒影",
		"水彩薰衣草花田,普罗旺斯黄昏",
		"未来城市空中花园,垂直森林建筑",
		"雪山湖泊倒影,清晨金色阳光",
		"敦煌飞天壁画风格少女,飘逸丝带",
		"蒸汽朋克机械心脏,黄铜齿轮细节",
		"深海发光水母群,幽蓝生物荧光",
		"江南烟雨小巷,油纸伞青石路",
	}
	ratios := []string{"1:1", "16:9", "9:16", "4:3"}
	sizes := map[string][2]int{"1:1": {1024, 1024}, "16:9": {1280, 720}, "9:16": {720, 1280}, "4:3": {1024, 768}}
	resolutions := []string{"1K", "2K"}

	now := time.Now()
	for i := 0; i < 20; i++ {
		ratio := ratios[i%len(ratios)]
		wh := sizes[ratio]
		pngBytes := gradientPNG(i+1, wh[0], wh[1])
		ts := now.Add(-time.Duration(i*47) * time.Minute) // spread over ~15h
		filename := ts.Format("20060102-150405") + "-" + randUpper(8) + ".png"
		rel := owner + "/" + filename
		if err := store.Put(ctx, rel, pngBytes, "image/png"); err != nil {
			log.Fatalf("put %s: %v", rel, err)
		}
		_ = store.Put(ctx, rel+".thumb.jpg", thumbJPEG(pngBytes, 320), "image/jpeg")

		ev := &model.EventLog{
			ID:         "evt-" + randUpper(12),
			TS:         ts,
			Kind:       "image",
			Status:     "success",
			Model:      modelIDs[i%len(modelIDs)],
			Provider:   "channel",
			Prompt:     prompts[i%len(prompts)],
			Ratio:      ratio,
			Resolution: resolutions[i%len(resolutions)],
			Source:     "user",
			UserID:     u.ID,
			Cost:       6,
			File:       rel,
			ElapsedMS:  3500 + (i*937)%8000,
			CreatedAt:  ts,
			UpdatedAt:  ts,
		}
		if err := db.Create(ev).Error; err != nil {
			log.Fatalf("insert event: %v", err)
		}
		fmt.Printf("  [%02d] %s (%s)\n", i+1, rel, ratio)
	}
	fmt.Println("done: 20 images seeded")
}
