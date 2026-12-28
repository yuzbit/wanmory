package assets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/google/uuid"
)

// 视频的封面是它的第一帧：点开、开始播放时画面从封面接着动，不会跳一下（苹果的「照片」也是这样）。
// 开头是黑的（影片的淡入）才往后找。颜色按播放时的样子转好，HDR 视频也一样（见 tone.go）。
//
// AI（搜索、人脸、认字）看的还是第 1 秒的预览图：换掉它，人脸的位置就对不上了。所以封面另存一个文件 <id>-start.jpeg，
// 网格的缩略图从它缩小

const coverVersion = 1

// coverPath 是视频封面（1440 像素）存在哪，和预览图放在一起
func coverPath(preview string) string {
	return strings.TrimSuffix(preview, "-preview.jpeg") + "-start.jpeg"
}

// viewPath 是给人看的预览图：视频是封面，还没做好时和照片一样是预览图
func (a *Asset) viewPath() string {
	if a.Type == TypeVideo {
		p := coverPath(*a.PreviewPath)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return *a.PreviewPath
}

// makeCover 做视频的封面和缩略图，都是先写临时文件再改名：以前的可能正有人在看
func makeCover(ctx context.Context, video, thumb, preview string) error {
	b, err := videoCover(ctx, video, previewSize)
	if err != nil {
		return err
	}
	dest := coverPath(preview)
	big, small := dest+".tmp.jpeg", thumb+".tmp.webp"
	defer os.Remove(big)
	defer os.Remove(small)
	if err := os.WriteFile(big, b, 0o644); err != nil {
		return err
	}
	if err := vipsThumbnail(ctx, big, small, thumbnailSize, "Q=80"); err != nil {
		return err
	}
	if err := os.Rename(small, thumb); err != nil {
		return err
	}
	return os.Rename(big, dest)
}

// videoCover 返回视频的封面（JPEG，长边不超过 px）：第一帧，黑的就看第 1 秒、第 5 秒，都黑还是用第一帧
func videoCover(ctx context.Context, path string, px int) ([]byte, error) {
	kind := lookAt(ctx, path)
	var first []byte
	var lastErr error
	for _, at := range []string{"", "1", "5"} {
		b, err := coverFrame(ctx, path, at, kind.matrix, px)
		if err != nil {
			lastErr = err
			continue
		}
		img, err := jpeg.Decode(bytes.NewReader(b))
		if err != nil {
			lastErr = err
			continue
		}
		dark := isDark(img)
		if dark && first != nil {
			continue
		}
		if kind.tone != nil {
			var out bytes.Buffer
			if err := jpeg.Encode(&out, kind.tone(img), &jpeg.Options{Quality: 90}); err != nil {
				return nil, err
			}
			b = out.Bytes()
		}
		if !dark {
			return b, nil
		}
		first = b
	}
	if first == nil {
		return nil, lastErr
	}
	return first, nil
}

type videoKind struct {
	matrix string                        // 视频没有写明颜色矩阵时，告诉 FFmpeg 是哪种；空的是不用说
	tone   func(image.Image) image.Image // HDR 转成普通颜色；普通视频是 nil
}

// lookAt 看视频的颜色是哪种。镜像里没有 ffprobe，读 ffmpeg 打印的说明，例如 yuv420p10le(tv, bt2020nc/bt2020/arib-std-b67)
func lookAt(ctx context.Context, path string) videoKind {
	out, _ := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-nostdin", "-i", path).CombinedOutput() // 没有输出文件，一定报错
	return colorsOf(string(out))
}

func colorsOf(info string) videoKind {
	for line := range strings.Lines(info) {
		if !strings.Contains(line, "Stream #") || !strings.Contains(line, "Video:") || strings.Contains(line, "attached pic") {
			continue
		}
		switch {
		case strings.Contains(line, "arib-std-b67"):
			return videoKind{tone: toneHLG}
		case strings.Contains(line, "smpte2084"):
			return videoKind{tone: tonePQ}
		case !strings.Contains(line, "bt709") && !strings.Contains(line, "smpte170m") && !strings.Contains(line, "bt470bg") && !strings.Contains(line, "bt2020"):
			return videoKind{matrix: "bt709"} // 播放器对没写明的高清视频也是这样当的
		}
		return videoKind{}
	}
	return videoKind{}
}

func coverFrame(ctx context.Context, path, at, matrix string, px int) ([]byte, error) {
	args := []string{"-v", "error", "-nostdin"}
	if at != "" {
		args = append(args, "-ss", at)
	}
	// JPEG 的颜色矩阵是 bt601：不写明的话 FFmpeg 不转换，红色会发暗
	scale := fmt.Sprintf("scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease:out_color_matrix=bt601:out_range=pc", px, px)
	if matrix != "" {
		scale += ":in_color_matrix=" + matrix
	}
	args = append(args, "-i", path, "-vf", scale+",format=yuvj420p", "-frames:v", "1", "-q:v", "2", "-f", "mjpeg", "pipe:1")
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err == nil && len(b) == 0 {
		err = errors.New("no frame captured")
	}
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

// isDark：几乎整个画面都是黑的（夜景里总有亮的地方）
func isDark(img image.Image) bool {
	b := img.Bounds()
	step := max(1, max(b.Dx(), b.Dy())/200)
	lit, all := 0, 0
	for y := b.Min.Y; y < b.Max.Y; y += step {
		for x := b.Min.X; x < b.Max.X; x += step {
			r, g, bl, _ := img.At(x, y).RGBA()
			if max(r, g, bl)>>8 > 40 {
				lit++
			}
			all++
		}
	}
	return lit*50 < all
}

// BackfillCovers 给以前的视频重新做封面，从新到旧一个个做，启动时在后台跑一遍。原文件读不到的（盘没有挂上）下次启动再做
func (s *Service) BackfillCovers(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, original_path, thumbnail_path, preview_path FROM assets
		WHERE type = 'video' AND cover_version < $1 AND thumbnail_path IS NOT NULL AND preview_path IS NOT NULL
		ORDER BY created_at DESC`, coverVersion)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("assets: cannot list the videos that need a new cover: %v", err)
		}
		return
	}
	type item struct {
		id                    uuid.UUID
		video, thumb, preview string
	}
	var list []item
	for rows.Next() {
		var it item
		if err = rows.Scan(&it.id, &it.video, &it.thumb, &it.preview); err != nil {
			break
		}
		list = append(list, it)
	}
	rows.Close()
	if err == nil {
		err = rows.Err()
	}
	if err != nil {
		log.Printf("assets: cannot list the videos that need a new cover: %v", err)
		return
	}
	done := 0
	for _, it := range list {
		if missing(it.video) {
			continue
		}
		one, cancel := context.WithTimeout(ctx, time.Minute)
		err := makeCover(one, it.video, it.thumb, it.preview)
		blur := ""
		if err == nil {
			blur = makeBlur(one, it.thumb)
			done++
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("assets: keeping the old cover of video %s: %s", it.id, oneLine(err))
		}
		// 做不出来的也记下，不用每次启动都试；以前的封面还在
		if _, err := s.db.ExecContext(ctx, `UPDATE assets SET cover_version = $2, blur = COALESCE(NULLIF($3, ''), blur) WHERE id = $1`, it.id, coverVersion, blur); err != nil {
			if ctx.Err() == nil {
				log.Printf("assets: cannot save the new cover of video %s: %v", it.id, err)
			}
			return
		}
		// 照片在做的时候被永久删除了：刚写的文件没人要了
		var there bool
		if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM assets WHERE id = $1)`, it.id).Scan(&there); err == nil && !there {
			os.Remove(it.thumb)
			os.Remove(coverPath(it.preview))
		}
	}
	if done > 0 {
		log.Printf("assets: made new covers for %d existing videos", done)
	}
}
