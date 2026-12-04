package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"goprobuddy/internal/gopro"
)

// crashHunt repeats the app's traffic in stages and reports whether the camera survives each.
func crashHunt(c *gopro.Client, ble *gopro.BLECamera) {
	alive := func(stage string) bool {
		ctx, cancel := ctxT(4 * time.Second)
		defer cancel()
		herr := c.Ping(ctx)
		var berr error
		if ble != nil {
			berr = ble.KeepAlive()
		}
		ok := herr == nil && berr == nil
		report("alive after "+stage, map[bool]error{true: nil, false: fmt.Errorf("http=%v ble=%v", herr, berr)}[ok], time.Now().Format("15:04:05"))
		return ok
	}
	tick := func() {
		ctx, cancel := ctxT(8 * time.Second)
		defer cancel()
		_ = c.KeepAlive(ctx)
		if ble != nil {
			_ = ble.KeepAlive()
		}
		st, err := c.Status(ctx)
		fmt.Printf("    %s status err=%v battery=%d%%\n", time.Now().Format("15:04:05"), err, st.BatteryPercent)
	}
	// Stage 1: idle like the app's keepAlive loop.
	for i := 0; i < 15; i++ {
		tick()
		time.Sleep(3 * time.Second)
	}
	if !alive("45s idle polling") {
		return
	}
	ctx, cancel := ctxT(20 * time.Second)
	media, err := c.ListMedia(ctx)
	cancel()
	report("list media", err, fmt.Sprint(len(media)))
	// Stage 2: 10 thumbnails one at a time.
	for i := 0; i < 10 && i < len(media); i++ {
		ctx, cancel := ctxT(10 * time.Second)
		t0 := time.Now()
		b, err := c.Thumbnail(ctx, media[len(media)-1-i])
		cancel()
		fmt.Printf("    thumb %s %d bytes %v err=%v\n", media[len(media)-1-i].Name, len(b), time.Since(t0).Round(time.Millisecond), err)
	}
	if !alive("10 sequential thumbnails") {
		return
	}
	// Stage 3: the rest, 3 at a time, with status polling running alongside (as in the app).
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(3 * time.Second):
				tick()
			}
		}
	}()
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	var mu sync.Mutex
	fails := 0
	for i := 10; i < len(media); i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(m gopro.MediaItem) {
			defer wg.Done()
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := c.Thumbnail(ctx, m); err != nil {
				mu.Lock()
				fails++
				mu.Unlock()
				fmt.Printf("    %s thumb %s err=%v\n", time.Now().Format("15:04:05"), m.Name, err)
			}
		}(media[len(media)-1-i])
	}
	wg.Wait()
	close(stop)
	fmt.Printf("    parallel thumbnails: %d of %d failed\n", fails, len(media)-10)
	if !alive("parallel thumbnails") {
		return
	}
	for i := 0; i < 10; i++ {
		tick()
		time.Sleep(3 * time.Second)
	}
	alive("30s more idle")
}
