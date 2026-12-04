// Command hwtest exercises every camera feature against a real GoPro and prints PASS/FAIL.
// Usage: go run ./cmd/hwtest [outdir]   (temporary; not part of the app)
package main

import (
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"goprobuddy/internal/diag"
	"goprobuddy/internal/gopro"
)

var results []string

func report(name string, err error, detail string) {
	s := "PASS"
	if err != nil {
		s = "FAIL"
		detail = err.Error() + " " + detail
	}
	line := fmt.Sprintf("%-4s %-28s %s", s, name, detail)
	results = append(results, line)
	fmt.Println(line)
}

func ctxT(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func main() {
	out := os.TempDir()
	if len(os.Args) > 1 {
		out = os.Args[1]
	}
	if p, err := diag.Enable("hwtest"); err == nil {
		fmt.Println("diagnostic log:", p)
	}
	defer func() {
		fmt.Println("\n===== SUMMARY =====")
		for _, r := range results {
			fmt.Println(r)
		}
	}()

	ip := gopro.FindUSBCamera()
	var ble *gopro.BLECamera
	if ip == "" {
		// 1. BLE scan
		var cam *gopro.FoundCamera
		err := gopro.Scan(12*time.Second, func(c gopro.FoundCamera) {
			if cam == nil {
				cc := c
				cam = &cc
			}
		})
		if err == nil && cam == nil {
			err = errors.New("no camera found")
		}
		report("BLE scan", err, func() string {
			if cam != nil {
				return fmt.Sprintf("%s rssi=%d", cam.Name, cam.RSSI)
			}
			return ""
		}())
		if cam == nil {
			goto wifiOnly
		}
		// 2. BLE connect + Wi-Fi on + credentials
		ble, err = gopro.Connect(*cam)
		report("BLE connect/pair", err, "")
		if err != nil {
			return
		}
		defer ble.Close()
		report("BLE keep-alive", ble.KeepAlive(), "")
		if os.Getenv("POWER_OFF") != "" {
			report("BLE sleep (power off)", ble.Sleep(), "")
			time.Sleep(8 * time.Second)
			err := ble.KeepAlive()
			report("camera dropped BLE link", map[bool]error{true: nil, false: errors.New("link still up")}[err != nil], fmt.Sprint(err))
			return
		}
		report("BLE enable Wi-Fi AP", ble.EnableWiFi(), "")
		ssid, pass, err := ble.WiFiCredentials()
		report("BLE read Wi-Fi creds", err, fmt.Sprintf("ssid=%q", ssid))
		if err != nil {
			return
		}
		// 3. Join Wi-Fi
		t0 := time.Now()
		err = gopro.JoinWiFi(ssid, pass)
		report("Join camera Wi-Fi", err, fmt.Sprintf("in %v, state=%s", time.Since(t0).Round(time.Second), gopro.WiFiState()))
		if err != nil {
			return
		}
		ip = gopro.DefaultIP
	} else {
		report("USB camera detected", nil, ip)
	}

wifiOnly:
	if ip == "" {
		fmt.Println("    no Bluetooth: testing over the Wi-Fi the PC is already on")
		ip = gopro.DefaultIP
	}
	c := gopro.NewClient(ip)
	var err error
	var ctx context.Context
	var cancel context.CancelFunc
	for i := 0; i < 15; i++ { // like the app: HTTP comes up a few seconds after Wi-Fi
		ctx, cancel = ctxT(8 * time.Second)
		err = c.Ping(ctx)
		cancel()
		if err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	report("HTTP ping", err, ip)
	if err != nil {
		return
	}

	if os.Getenv("CRASH_HUNT") != "" {
		crashHunt(c, ble)
		return
	}
	ctx, cancel = ctxT(10 * time.Second)
	report("HTTP keep-alive", c.KeepAlive(ctx), "")
	st, err := c.Status(ctx)
	cancel()
	report("Status", err, fmt.Sprintf("model=%q battery=%d%% sdFreeGB=%.1f noSD=%v recording=%v",
		st.Model, st.BatteryPercent, float64(st.SDRemainingKB)/1e6, st.NoSDCard, st.Recording))

	// Settings
	ctx, cancel = ctxT(20 * time.Second)
	settings, filters, err := c.Settings(ctx)
	cancel()
	report("Settings definition", err, fmt.Sprintf("%d settings, %d filters", len(settings), len(filters)))
	ctx, cancel = ctxT(10 * time.Second)
	status, values, err := c.CameraState(ctx)
	cancel()
	report("Camera state", err, fmt.Sprintf("%d status, %d setting values", len(status), len(values)))
	if len(settings) > 0 && values != nil {
		blocked := gopro.Blocked(filters, status, values)
		groups := map[string][]string{}
		for _, s := range settings {
			cur := "?"
			for _, o := range s.Options {
				if v, ok := values[s.ID]; ok && v == o.Value {
					cur = o.Name
				}
			}
			groups[s.Group] = append(groups[s.Group], fmt.Sprintf("%s(%d)=%s", s.Name, s.ID, cur))
		}
		for g, l := range groups {
			fmt.Printf("    [%s] %s\n", g, strings.Join(l, "; "))
		}
		// Change a harmless setting and revert. Prefer auto power-off (59), else GPS (83).
		var target *gopro.Setting
		for _, want := range []int{59, 83} {
			for i := range settings {
				if settings[i].ID == want {
					target = &settings[i]
				}
			}
			if target != nil {
				break
			}
		}
		if target != nil {
			orig := values[target.ID]
			alt := -1
			for _, o := range target.Options {
				if o.Value != orig && !blocked[target.ID][o.Value] {
					alt = o.Value
					break
				}
			}
			ctx, cancel = ctxT(15 * time.Second)
			err := c.SetSetting(ctx, target.ID, alt)
			_, v2, _ := c.CameraState(ctx)
			if err == nil && v2[target.ID] != alt {
				err = fmt.Errorf("camera reports %d after setting %d", v2[target.ID], alt)
			}
			report("Set setting", err, fmt.Sprintf("%s: %d -> %d", target.Name, orig, alt))
			err = c.SetSetting(ctx, target.ID, orig)
			_, v3, _ := c.CameraState(ctx)
			if err == nil && v3[target.ID] != orig {
				err = fmt.Errorf("camera reports %d after revert", v3[target.ID])
			}
			report("Revert setting", err, fmt.Sprintf("back to %d", orig))
			cancel()
		}
		// A deliberately blocked option should be refused.
	}

	// Media list
	ctx, cancel = ctxT(30 * time.Second)
	media, err := c.ListMedia(ctx)
	cancel()
	nv, np := 0, 0
	for _, m := range media {
		if m.IsVideo() {
			nv++
		} else {
			np++
		}
	}
	report("List media", err, fmt.Sprintf("%d files (%d video, %d photo)", len(media), nv, np))

	if len(media) > 0 {
		ctx, cancel = ctxT(15 * time.Second)
		th, err := c.Thumbnail(ctx, media[len(media)-1])
		cancel()
		if err == nil {
			if _, _, derr := image.Decode(strings.NewReader(string(th))); derr != nil && len(th) < 100 {
				err = fmt.Errorf("bad thumbnail (%d bytes)", len(th))
			}
		}
		report("Thumbnail", err, fmt.Sprintf("%s %d bytes", media[len(media)-1].Name, len(th)))
	}

	// Record a short clip
	before := len(media)
	var newest *gopro.MediaItem
	var shutter func(on bool) error
	err = errors.New("skipped")
	if os.Getenv("SKIP_SHUTTER") != "" {
		goto download
	}
	shutter = func(on bool) error {
		if ble != nil {
			return ble.SetShutter(on)
		}
		ctx, cancel := ctxT(15 * time.Second)
		defer cancel()
		return c.SetShutter(ctx, on)
	}
	err = shutter(true)
	if err == nil {
		for i := 0; i < 5; i++ { // keep the camera awake over BLE while HTTP is down
			if ble != nil {
				_ = ble.KeepAlive()
			}
			time.Sleep(time.Second)
		}
		err = shutter(false)
	}
	if err == nil {
		t0 := time.Now()
		for i := 0; i < 20; i++ {
			ctx, cancel = ctxT(4 * time.Second)
			perr := c.Ping(ctx)
			cancel()
			if perr == nil {
				break
			}
		}
		fmt.Printf("    HTTP back %v after stop\n", time.Since(t0).Round(time.Millisecond))
	}
	if err == nil {
		for i := 0; i < 10; i++ {
			time.Sleep(time.Second)
			ctx, cancel = ctxT(20 * time.Second)
			media, _ = c.ListMedia(ctx)
			cancel()
			if len(media) > before {
				break
			}
		}
		if len(media) <= before {
			err = errors.New("no new file appeared after recording")
		} else {
			sort.Slice(media, func(i, j int) bool { return media[i].Created.Before(media[j].Created) })
			m := media[len(media)-1]
			newest = &m
			if m.Size < 1e6 {
				err = fmt.Errorf("new clip %s is only %d bytes", m.Name, m.Size)
			}
		}
	}
download:
	report("Record (shutter)", err, func() string {
		if newest != nil {
			return fmt.Sprintf("new file %s %.1f MB", newest.Path(), float64(newest.Size)/1e6)
		}
		return ""
	}())

	if newest == nil {
		for i := range media {
			if media[i].IsVideo() && media[i].Size > 5e6 && (newest == nil || media[i].Size < newest.Size) {
				newest = &media[i]
			}
		}
	}
	// Download: smallest file fully, then interrupted+resumed download of the new clip.
	dl := filepath.Join(out, "hwtest-downloads")
	_ = os.RemoveAll(dl)
	_ = os.MkdirAll(dl, 0o755)
	ctx, cancel = ctxT(10 * time.Second)
	report("Turbo transfer on", c.SetTurbo(ctx, true), "")
	cancel()
	if newest != nil {
		m := *newest
		// Interrupt partway.
		ctx, cancel = context.WithCancel(context.Background())
		var got int64
		_, err1 := c.Download(ctx, m, dl, func(done, total int64) {
			atomic.StoreInt64(&got, done)
			if done > total/3 {
				cancel()
			}
		})
		cancel()
		partial := atomic.LoadInt64(&got)
		fmt.Printf("    interrupted at %d/%d bytes (err=%v)\n", partial, m.Size, err1)
		t0 := time.Now()
		var first int64 = -1
		ctx, cancel = ctxT(5 * time.Minute)
		p, err := c.Download(ctx, m, dl, func(done, total int64) {
			if first < 0 {
				first = done
			}
		})
		cancel()
		var detail string
		if err == nil {
			fi, serr := os.Stat(p)
			if serr != nil {
				err = serr
			} else if fi.Size() != m.Size {
				err = fmt.Errorf("size %d != %d", fi.Size(), m.Size)
			} else {
				detail = fmt.Sprintf("%s %.1f MB in %v, %.1f MB/s, resumed from %d, mtime=%s",
					filepath.Base(p), float64(fi.Size())/1e6, time.Since(t0).Round(time.Millisecond),
					float64(fi.Size()-max(first, 0))/1e6/time.Since(t0).Seconds(), first, fi.ModTime().Format(time.DateTime))
			}
		}
		report("Download (resume)", err, detail)
		// Skip when already present.
		ctx, cancel = ctxT(30 * time.Second)
		t0 = time.Now()
		_, err = c.Download(ctx, m, dl, nil)
		cancel()
		report("Download (skip existing)", err, fmt.Sprintf("took %v", time.Since(t0).Round(time.Millisecond)))
	}
	var photo *gopro.MediaItem
	for i := range media {
		if !media[i].IsVideo() && (photo == nil || media[i].Size < photo.Size) {
			photo = &media[i]
		}
	}
	if photo != nil {
		ctx, cancel = ctxT(2 * time.Minute)
		p, err := c.Download(ctx, *photo, dl, nil)
		cancel()
		report("Download photo", err, p)
	}
	ctx, cancel = ctxT(10 * time.Second)
	report("Turbo transfer off", c.SetTurbo(ctx, false), "")
	cancel()

	// Live preview
	var frames int64
	var last atomic.Pointer[image.RGBA]
	ctx, cancel = ctxT(12 * time.Second)
	err = c.RunPreview(ctx, func(f *image.RGBA) { atomic.AddInt64(&frames, 1); last.Store(f) })
	cancel()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		err = nil
	}
	if err == nil && frames == 0 {
		err = errors.New("no frames decoded")
	}
	report("Live preview", err, fmt.Sprintf("%d frames in 12s", frames))
	if f := last.Load(); f != nil {
		savePNG(filepath.Join(out, "hwtest-preview.png"), f)
	}

	// Webcam (in-app decode)
	frames = 0
	last.Store(nil)
	time.Sleep(2 * time.Second)
	ctx, cancel = ctxT(20 * time.Second)
	err = c.RunWebcam(ctx, 12, 0, func(port int) { fmt.Println("    webcam streaming to udp port", port) },
		func(f *image.RGBA) { atomic.AddInt64(&frames, 1); last.Store(f) })
	cancel()
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		err = nil
	}
	if err == nil && frames == 0 {
		err = errors.New("no frames decoded")
	}
	report("Webcam 1080p Wide", err, fmt.Sprintf("%d frames in 20s", frames))
	if f := last.Load(); f != nil {
		savePNG(filepath.Join(out, "hwtest-webcam.png"), f)
	}

	ctx, cancel = ctxT(10 * time.Second)
	st, err = c.Status(ctx)
	cancel()
	report("Status after tests", err, fmt.Sprintf("battery=%d%% recording=%v", st.BatteryPercent, st.Recording))
}
