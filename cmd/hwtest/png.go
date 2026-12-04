package main

import (
	"image"
	_ "image/jpeg"
	"image/png"
	"os"
)

func savePNG(path string, img *image.RGBA) {
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	_ = png.Encode(f, img)
}
