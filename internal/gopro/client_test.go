package gopro

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseMediaList(t *testing.T) {
	body := []byte(`{"id":"1","media":[{"d":"100GOPRO","fs":[
		{"n":"GX010001.MP4","cre":"1696000000","mod":"1696000000","s":"123456789"},
		{"n":"G0010003.JPG","cre":"1696000100","mod":"1696000100","b":"3","l":"5","g":"1"}
	]}]}`)
	items, err := parseMediaList(body)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"GX010001.MP4", "G0010003.JPG", "G0010004.JPG", "G0010005.JPG"}
	if len(items) != len(want) {
		t.Fatalf("got %d items, want %d: %+v", len(items), len(want), items)
	}
	for i, w := range want {
		if items[i].Name != w {
			t.Errorf("item %d = %s, want %s", i, items[i].Name, w)
		}
	}
	if items[0].Size != 123456789 || !items[0].IsVideo() || items[1].IsVideo() {
		t.Errorf("bad fields: %+v", items[0])
	}
	c := NewClient("")
	if got := c.FileURL(items[0]); got != "http://10.5.5.9:8080/videos/DCIM/100GOPRO/GX010001.MP4" {
		t.Errorf("FileURL = %s", got)
	}
}

func TestCameraTimeIsLocalWallClock(t *testing.T) {
	// 1796429282 reads as 2026-12-05 00:08:02 "UTC": a clip shot at 00:08 on a camera in
	// UTC+6. That is the camera's local clock, not a real instant.
	got := cameraTime(1796429282)
	if got.Location() != time.Local || got.Hour() != 0 || got.Minute() != 8 || got.Day() != 5 {
		t.Fatalf("got %v, want 2026-12-05 00:08:02 local", got)
	}
}

func TestDownloadSkipNilProgress(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.MP4"), []byte("xyz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewClient("127.0.0.1:1").Download(context.Background(), MediaItem{Dir: "100GOPRO", Name: "a.MP4", Size: 3}, dir, nil); err != nil {
		t.Fatal(err)
	}
}
