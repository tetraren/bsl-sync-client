package main

import (
	"bytes"
	"embed"
	"image"
	"image/png"
	"unsafe"

	"bsl-sync-client/internal/patchdiff"
	"github.com/lxn/win"
)

//go:embed metaicons/100/*.png metaicons/125/*.png metaicons/150/*.png metaicons/175/*.png metaicons/200/*.png
var metaIconsFS embed.FS

func iconScaleForDPI(dpi int) (scaleDir string, pixelSize int) {
	switch {
	case dpi <= 108:
		return "100", 16
	case dpi <= 132:
		return "125", 20
	case dpi <= 156:
		return "150", 24
	case dpi <= 180:
		return "175", 28
	default:
		return "200", 32
	}
}

// buildMetadataImageList creates a DPI-matched Win32 HIMAGELIST (TVSIL_NORMAL)
// containing only the 1C metadata icons referenced by treeRoot.
func buildMetadataImageList(dpi int, root *patchdiff.TreeNode) (win.HIMAGELIST, map[string]int32, int) {
	scaleDir, size := iconScaleForDPI(dpi)
	needed := make([]string, 0, 16)
	seen := make(map[string]bool)
	var collect func(*patchdiff.TreeNode)
	collect = func(n *patchdiff.TreeNode) {
		if n == nil {
			return
		}
		name := n.Icon
		if name == "" {
			name = "configuration"
		}
		if !seen[name] {
			seen[name] = true
			needed = append(needed, name)
		}
		for _, c := range n.Children {
			collect(c)
		}
	}
	collect(root)
	if !seen["configuration"] {
		needed = append(needed, "configuration")
	}

	imgList := win.ImageList_Create(int32(size), int32(size), win.ILC_COLOR32, int32(len(needed)), 4)
	if imgList == 0 {
		return 0, nil, size
	}
	indices := make(map[string]int32, len(needed))
	for _, name := range needed {
		raw, err := metaIconsFS.ReadFile("metaicons/" + scaleDir + "/" + name + ".png")
		if err != nil {
			raw, err = metaIconsFS.ReadFile("metaicons/" + scaleDir + "/configuration.png")
			if err != nil {
				continue
			}
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			continue
		}
		hbmp := imageToPremultipliedDIB(img, size)
		if hbmp == 0 {
			continue
		}
		idx := win.ImageList_Add(imgList, hbmp, 0)
		win.DeleteObject(win.HGDIOBJ(hbmp))
		if idx >= 0 {
			indices[name] = idx
		}
	}
	return imgList, indices, size
}

func imageToPremultipliedDIB(src image.Image, size int) win.HBITMAP {
	bi := win.BITMAPINFO{
		BmiHeader: win.BITMAPINFOHEADER{
			BiSize:        uint32(unsafe.Sizeof(win.BITMAPINFOHEADER{})),
			BiWidth:       int32(size),
			BiHeight:      -int32(size), // top-down
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: win.BI_RGB,
		},
	}
	hdc := win.GetDC(0)
	var bits unsafe.Pointer
	hbmp := win.CreateDIBSection(hdc, &bi.BmiHeader, win.DIB_RGB_COLORS, &bits, 0, 0)
	win.ReleaseDC(0, hdc)
	if hbmp == 0 || bits == nil {
		return 0
	}

	pixels := unsafe.Slice((*uint32)(bits), size*size)
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return hbmp
	}

	for y := 0; y < size; y++ {
		sy := b.Min.Y + y*srcH/size
		for x := 0; x < size; x++ {
			sx := b.Min.X + x*srcW/size
			r16, g16, b16, a16 := src.At(sx, sy).RGBA()
			// image.Color.RGBA() already returns alpha-premultiplied 16-bit values.
			r := uint32(r16 >> 8)
			g := uint32(g16 >> 8)
			bl := uint32(b16 >> 8)
			a := uint32(a16 >> 8)
			pixels[y*size+x] = (a << 24) | (r << 16) | (g << 8) | bl
		}
	}
	return hbmp
}
